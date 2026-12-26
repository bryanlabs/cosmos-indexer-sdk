package taxapi

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// DefaultReportRowCap is the largest wallet history, in taxable event rows,
// that a report is built from on request. A report holds its whole input, its
// priced rows and its CSV in memory. Fees are not in that count: a report's
// events and fees together are held to reportRowsPerCap times the cap as they
// are read. Measured on 2026-12-26 under the API pod's GOMEMLIMIT of 1600 MiB,
// a report of 250,000 events and 250,000 fees peaked at 1.56 GiB and one of
// 500,000 fees at 1.48 GiB, inside the pod's 2 GiB; 1,043,063 fees took 2.44.
const DefaultReportRowCap = 250000

// reportRowsPerCap times the row cap is the most event and fee rows a report
// reads together. A fee row takes about 60% of the memory of an event row, so
// a wallet with few events may have more fees than the cap.
const reportRowsPerCap = 2

// reportRowCapSQL counts a wallet's rows in the period, stopping one past the
// cap. The OFFSET 0 fence keeps the address indexes in charge, as in
// privateWalletTaxEventsSQL, so the planner never scans the time index. It is
// the exact count, run only when the index-only bounds below cannot decide.
const reportRowCapSQL = `SELECT count(*) FROM (
 SELECT 1 FROM (SELECT timestamp FROM taxable_events WHERE from_addr = ? OR to_addr = ? OFFSET 0) wallet_events
 WHERE timestamp >= ? AND timestamp < ? LIMIT ?
) capped`

// reportRowCapFromSQL counts the wallet's sent rows in the period, and among
// them its self-transfers, from the (from_addr, denom, timestamp) INCLUDE
// (category, to_addr) index without reading the table.
const reportRowCapFromSQL = `SELECT count(*) AS rows, count(*) FILTER (WHERE to_addr = ?) AS self FROM (
 SELECT to_addr FROM taxable_events WHERE from_addr = ? AND timestamp >= ? AND timestamp < ? LIMIT ?
) capped`

// reportRowCapToSQL counts the wallet's received rows over all time from the
// to_addr index. That index has no timestamp, so this is the period's count
// only when the period spans every stored row, and an upper bound otherwise.
const reportRowCapToSQL = `SELECT count(*) FROM (SELECT 1 FROM taxable_events WHERE to_addr = ? LIMIT ?) capped`

// reportRowCapSpanSQL is the stored rows' first and last time, read from the
// two ends of the time index, and whether any row has no time (such a row is
// in the all-time received count but in no period).
const reportRowCapSpanSQL = `SELECT min(timestamp) AS first, max(timestamp) AS last,
 EXISTS (SELECT 1 FROM taxable_events WHERE timestamp IS NULL) AS undated FROM taxable_events`

// reportRowCapWorkMem lets the exact count's bitmap stay exact on a wallet
// with hundreds of thousands of rows, instead of going lossy at the default
// 4MB and rechecking every row of each heap page it touches.
const reportRowCapWorkMem = "64MB"

// reportTooLarge is returned when the wallets have more rows than a report can
// hold in memory on request: before any input is read when their events alone
// pass the cap, and while it is read when their events and fees together do.
type reportTooLarge struct {
	Limit int64
}

func (e reportTooLarge) Error() string {
	return fmt.Sprintf("This wallet history has more than %s transaction records, more than a report can be built from on request (limit %s records). Choose a shorter period, such as one year or one month.",
		groupedCount(e.Limit), groupedCount(e.Limit))
}

func groupedCount(n int64) string {
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// SetReportRowCap sets the largest wallet history a report reads on request.
// Zero or less turns the check off; that is the default, so batch tools that
// build reports outside the API keep reading every row.
func (s *Server) SetReportRowCap(rows int64) {
	if rows < 0 {
		rows = 0
	}
	s.reportRowCap = rows
}

// reportRowBudget is the rows a report being read may still hold. A nil budget
// has no limit.
type reportRowBudget struct {
	limit, used int64
}

// newReportRowBudget is a full budget for one report, or for one window of a
// report read in windows, and nil when the row cap is off.
func (s *Server) newReportRowBudget() *reportRowBudget {
	if s.reportRowCap <= 0 {
		return nil
	}
	return &reportRowBudget{limit: s.reportRowCap * reportRowsPerCap}
}

// take counts rows already read against the budget.
func (b *reportRowBudget) take(rows int) error {
	if b == nil {
		return nil
	}
	if b.over(int64(rows)) {
		return reportTooLarge{Limit: b.limit}
	}
	b.used += int64(rows)
	return nil
}

// over reports whether rows more would pass the budget.
func (b *reportRowBudget) over(rows int64) bool {
	return b != nil && b.used+rows > b.limit
}

// limitSQL stops a read one row past the budget, enough for take to refuse it.
func (b *reportRowBudget) limitSQL() string {
	if b == nil {
		return ""
	}
	return fmt.Sprintf(" LIMIT %d", b.limit-b.used+1)
}

// checkReportRowCap refuses a report whose wallets together have more rows in
// [start, end) than the cap, before the report input is read. The count is an
// upper bound on the report's own rows: it spans every chain the database
// holds and counts a self-transfer once.
//
// Each wallet is first bounded from index-only counts. Its rows in the period
// are its sent rows plus its received rows less its self-transfers. The sent
// rows and self-transfers in the period are exact; the received rows are
// counted over all time, which is exact when the period spans every stored
// row and an upper bound otherwise. The wallets are refused when the lower
// bounds already pass the cap, allowed when the upper bounds stay under it,
// and only a request between the two runs the exact count. The verdict is
// always the exact count's.
func (s *Server) checkReportRowCap(addresses []string, start, end time.Time) error {
	if s.reportRowCap <= 0 {
		return nil
	}
	var lower, upper int64
	// The bounds are read in one snapshot, so the sent and received counts
	// of every wallet describe the same committed state.
	err := s.db.Transaction(func(tx *gorm.DB) error {
		return reportRowBounds(tx, s.reportRowCap, addresses, start, end, func(b reportRowBound) error {
			lower += b.lower
			if upper >= 0 && b.upper >= 0 {
				upper += b.upper
			} else {
				upper = -1
			}
			// A refusal the counts so far already prove needs no more reads.
			if lower > s.reportRowCap {
				return reportTooLarge{Limit: s.reportRowCap}
			}
			return nil
		})
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	if upper >= 0 && upper <= s.reportRowCap {
		return nil
	}
	return s.exactReportRowCap(addresses, start, end)
}

// reportRowBound is one wallet's row count in the period: at least lower, at
// most upper, and upper is -1 when no bound under the cap is known.
type reportRowBound struct {
	lower, upper int64
}

// reportRowBounds passes each wallet's bound to each in turn, stopping at the
// first error each returns.
func reportRowBounds(db *gorm.DB, rowCap int64, addresses []string, start, end time.Time, each func(reportRowBound) error) error {
	limit := rowCap + 1
	var span struct {
		First, Last *time.Time
		Undated     bool
	}
	if err := db.Raw(reportRowCapSpanSQL).Scan(&span).Error; err != nil {
		return err
	}
	whole := !span.Undated && (span.First == nil || (!start.After(*span.First) && end.After(*span.Last)))
	for _, addr := range addresses {
		var sent struct {
			Rows, Self int64
		}
		if err := db.Raw(reportRowCapFromSQL, addr, addr, start, end, limit).Scan(&sent).Error; err != nil {
			return err
		}
		var received int64
		if err := db.Raw(reportRowCapToSQL, addr, limit).Scan(&received).Error; err != nil {
			return err
		}
		b := reportRowBound{lower: sent.Rows, upper: -1}
		if whole && received > b.lower {
			b.lower = received
		}
		if sent.Rows < limit && received < limit {
			b.upper = sent.Rows + received - sent.Self
			if whole {
				b.lower = b.upper
			}
		}
		if err := each(b); err != nil {
			return err
		}
	}
	return nil
}

// exactReportRowCap is the exact count, for a request the bounds cannot
// decide. It runs in one transaction so its work_mem stays local to it.
func (s *Server) exactReportRowCap(addresses []string, start, end time.Time) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL work_mem = '" + reportRowCapWorkMem + "'").Error; err != nil {
			return err
		}
		var total int64
		for _, addr := range addresses {
			var n int64
			if err := tx.Raw(reportRowCapSQL, addr, addr, start, end, s.reportRowCap-total+1).Scan(&n).Error; err != nil {
				return err
			}
			if total += n; total > s.reportRowCap {
				return reportTooLarge{Limit: s.reportRowCap}
			}
		}
		return nil
	})
}

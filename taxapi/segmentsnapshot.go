package taxapi

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"time"

	"gorm.io/gorm"
)

// segmentSnapshot lends each read an exclusive transaction. PostgreSQL
// snapshots cover effective inclusions too. Never let a retry escape to
// the original pool or use one transaction concurrently across savepoints.
type segmentSnapshot chan *Server

var snapshotID = regexp.MustCompile(`^[0-9A-Fa-f]+-[0-9A-Fa-f]+-[0-9]+$`)

func (s *Server) withSegmentSnapshot(run func(*Server, segmentSnapshot) error) error {
	started := time.Now()
	opts := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	pool, pooled := s.db.Statement.ConnPool.(*sql.DB)
	return s.db.Transaction(func(tx *gorm.DB) error {
		// A nested GORM transaction is only a savepoint. It cannot upgrade
		// the caller's isolation or share its uncommitted data with importers.
		if !pooled {
			var level string
			if err := tx.Raw("SHOW transaction_isolation").Scan(&level).Error; err != nil {
				return err
			}
			if level != "repeatable read" && level != "serializable" {
				return errors.New("segmented balance build requires a stable snapshot")
			}
		}
		bind := func(db *gorm.DB) *Server {
			r := s.walletReader(db)
			r.settlementClock = s.settlementClock
			r.readOnlyLedger = true
			// Never consume coverage verified after our snapshot began. An
			// existing transaction of unknown age cannot use shared spans.
			if r.ledgerCovSince.IsZero() {
				if pooled {
					r.ledgerCovSince = started
				} else {
					r.ledgerCovShared = nil
				}
			}
			return r
		}
		primary := bind(tx)
		readers := make(segmentSnapshot, max(1, s.segmentReaders))
		readers <- primary
		if pooled && cap(readers) > 1 && pool.Stats().MaxOpenConnections != 1 {
			var id string
			if err := tx.Raw("SELECT pg_export_snapshot()").Scan(&id).Error; err != nil {
				return err
			}
			if !snapshotID.MatchString(id) {
				return errors.New("invalid segment snapshot identifier")
			}
			for len(readers) < cap(readers) {
				// Concurrent walks can each hold their primary. Never wait on
				// each other for optional read-ahead connections.
				ctx, cancel := context.WithTimeout(tx.Statement.Context, 250*time.Millisecond)
				conn, err := pool.Conn(ctx)
				cancel()
				if errors.Is(err, context.DeadlineExceeded) {
					break
				}
				if err != nil {
					return err
				}
				defer conn.Close()
				worker, err := conn.BeginTx(tx.Statement.Context, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
				if err != nil {
					return err
				}
				defer worker.Rollback()
				if _, err = worker.ExecContext(tx.Statement.Context, "SET TRANSACTION SNAPSHOT '"+id+"'"); err != nil {
					return err
				}
				db := tx.Session(&gorm.Session{NewDB: true, Initialized: true})
				db.Statement.ConnPool = worker
				readers <- bind(db.Session(&gorm.Session{NewDB: true}))
			}
		}
		return run(primary, readers)
	}, opts)
}

// Discard segment-local planner settings and recover after a speculative
// read error. RELEASE avoids accumulating savepoints on long walks.
func segmentScope(db *gorm.DB, read func() error) error {
	if err := db.Exec("SAVEPOINT segment_read").Error; err != nil {
		return err
	}
	err := read()
	if rollback := db.Exec("ROLLBACK TO SAVEPOINT segment_read").Error; rollback != nil {
		return errors.Join(err, rollback)
	}
	return errors.Join(err, db.Exec("RELEASE SAVEPOINT segment_read").Error)
}

package main

// The production database takes only reads that use an index. explainPool
// sits under gorm and asks Postgres for the plan of every SELECT before it
// runs: a plan with a sequential scan of a table holding more than a bound of
// rows is refused, so the read never starts. Each distinct statement's plan
// shape (node types, relations, estimated rows; never the values bound to
// it) is written to a private log.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"gorm.io/gorm"
)

type planNode struct {
	NodeType     string     `json:"Node Type"`
	RelationName string     `json:"Relation Name"`
	Schema       string     `json:"Schema"`
	IndexName    string     `json:"Index Name"`
	PlanRows     float64    `json:"Plan Rows"`
	TotalCost    float64    `json:"Total Cost"`
	Plans        []planNode `json:"Plans"`
}

type explainGuard struct {
	db       *sql.DB
	maxSeq   float64
	log      io.Writer
	mu       sync.Mutex
	tuples   map[string]float64
	logged   map[string]bool
	explains int
	refusals []string
}

func newExplainGuard(db *sql.DB, maxSeq float64, log io.Writer) *explainGuard {
	return &explainGuard{db: db, maxSeq: maxSeq, log: log, tuples: map[string]float64{}, logged: map[string]bool{}}
}

func isRead(q string) bool {
	s := strings.ToUpper(strings.TrimSpace(q))
	return strings.HasPrefix(s, "SELECT") || strings.HasPrefix(s, "WITH")
}

// relTuples is the planner's row count for a table, read once.
func (g *explainGuard) relTuples(ctx context.Context, pool gorm.ConnPool, rel string) (float64, error) {
	g.mu.Lock()
	n, ok := g.tuples[rel]
	g.mu.Unlock()
	if ok {
		return n, nil
	}
	if err := pool.QueryRowContext(ctx, "SELECT coalesce((SELECT reltuples::float8 FROM pg_class WHERE oid = to_regclass($1)), -1)", rel).Scan(&n); err != nil {
		return 0, err
	}
	g.mu.Lock()
	g.tuples[rel] = n
	g.mu.Unlock()
	return n, nil
}

func walk(n planNode, f func(planNode)) {
	f(n)
	for _, c := range n.Plans {
		walk(c, f)
	}
}

// check explains q and returns an error when its plan scans a large table
// sequentially.
func (g *explainGuard) check(ctx context.Context, pool gorm.ConnPool, q string, args []any) error {
	if !isRead(q) {
		return nil
	}
	var raw string
	if err := pool.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+q, args...).Scan(&raw); err != nil {
		return fmt.Errorf("explain: %w", err)
	}
	var plans []struct {
		Plan planNode `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) == 0 {
		return fmt.Errorf("explain output unreadable")
	}
	sum := sha256.Sum256([]byte(q))
	id := hex.EncodeToString(sum[:6])
	var shape []string
	var refuse string
	var werr error
	walk(plans[0].Plan, func(n planNode) {
		s := n.NodeType
		if n.RelationName != "" {
			s += " " + n.Schema + "." + n.RelationName
		}
		if n.IndexName != "" {
			s += " using " + n.IndexName
		}
		shape = append(shape, fmt.Sprintf("%s (est %.0f rows)", s, n.PlanRows))
		if n.NodeType == "Seq Scan" && n.RelationName != "" && refuse == "" {
			rel := n.RelationName
			if n.Schema != "" {
				rel = n.Schema + "." + rel
			}
			t, err := g.relTuples(ctx, pool, rel)
			if err != nil {
				werr = err
				return
			}
			if t < 0 || t > g.maxSeq {
				refuse = fmt.Sprintf("statement %s plans a sequential scan of %s (about %.0f rows, bound %.0f)", id, rel, t, g.maxSeq)
			}
		}
	})
	if werr != nil {
		return werr
	}
	g.mu.Lock()
	g.explains++
	if g.log != nil && !g.logged[id] {
		g.logged[id] = true
		fmt.Fprintf(g.log, "%s cost %.0f: %s\n", id, plans[0].Plan.TotalCost, strings.Join(shape, " > "))
	}
	if refuse != "" {
		g.refusals = append(g.refusals, refuse)
	}
	g.mu.Unlock()
	if refuse != "" {
		return fmt.Errorf("refused: %s", refuse)
	}
	return nil
}

// explainPool is a gorm connection pool (the database, or one transaction on
// it) whose reads are explained first.
type explainPool struct {
	inner gorm.ConnPool
	g     *explainGuard
}

func (p *explainPool) PrepareContext(ctx context.Context, q string) (*sql.Stmt, error) {
	return p.inner.PrepareContext(ctx, q)
}

func (p *explainPool) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return p.inner.ExecContext(ctx, q, args...)
}

func (p *explainPool) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if err := p.g.check(ctx, p.inner, q, args); err != nil {
		return nil, err
	}
	return p.inner.QueryContext(ctx, q, args...)
}

// QueryRowContext cannot return the refusal itself, so a refused read runs
// under a cancelled context and fails before reaching the server; the
// refusal is counted and printed at the end.
func (p *explainPool) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	if err := p.g.check(ctx, p.inner, q, args); err != nil {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		return p.inner.QueryRowContext(cctx, q, args...)
	}
	return p.inner.QueryRowContext(ctx, q, args...)
}

func (p *explainPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	b, ok := p.inner.(gorm.TxBeginner)
	if !ok {
		return nil, fmt.Errorf("nested transactions are not supported here")
	}
	tx, err := b.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &explainTx{explainPool{inner: tx, g: p.g}, tx}, nil
}

func (p *explainPool) GetDBConn() (*sql.DB, error) {
	return p.g.db, nil
}

// explainTx is one transaction. Only it commits: gorm takes a pool that
// can commit for a transaction already open.
type explainTx struct {
	explainPool
	tx *sql.Tx
}

func (t *explainTx) Commit() error   { return t.tx.Commit() }
func (t *explainTx) Rollback() error { return t.tx.Rollback() }

// BeginTx inside a transaction is refused; gorm uses savepoints there.
func (t *explainTx) BeginTx(context.Context, *sql.TxOptions) (gorm.ConnPool, error) {
	return nil, fmt.Errorf("a transaction is already open")
}

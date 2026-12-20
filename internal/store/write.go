package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/stilloo/jax/internal/clock"
)

type Request struct {
	Actor, Command, Ticket string
	Claim                  int
	RID, Detail            string
}
type Effect struct {
	Kind, Ticket  string
	Agent, Handle string
	OutboxID      int64
	Claim         int
}
type Result struct {
	Result   string
	Code     int
	Replayed bool
	Effects  []Effect
}
type Tx struct {
	conn    *sql.Conn
	ctx     context.Context
	request Request
	at      string
	effects []Effect
}

// Write commits a request or rejection once and returns effects in execution order.
func (s *Store) Write(ctx context.Context, req Request, fn func(*Tx) (string, error)) (result Result, err error) {
	err = s.immediate(ctx, func(conn *sql.Conn) error {
		if req.RID != "" {
			err = conn.QueryRowContext(ctx, "SELECT result FROM log WHERE rid=?", req.RID).Scan(&result.Result)
			if err == nil {
				result.Replayed = true
				if strings.HasPrefix(result.Result, "rejected:") {
					result.Code = 3
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		tx, err := s.newTx(ctx, conn, req)
		if err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, "SAVEPOINT rule"); err != nil {
			return err
		}
		result.Result, err = fn(tx)
		var rejected codedError
		if errors.As(err, &rejected) && rejected.exitCode() == 3 {
			if _, err = conn.ExecContext(ctx, "ROLLBACK TO rule"); err != nil {
				return err
			}
			tx.effects = nil
			result.Result = rejected.Error()
			result.Code = 3
		} else if err != nil {
			return err
		}
		if result.Result == "" {
			result.Result = "applied"
		}
		if _, err = conn.ExecContext(ctx, "RELEASE rule"); err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, "INSERT INTO log(at,rid,actor,command,ticket,claim,kind,result,detail) VALUES(?,NULLIF(?,''),?,?,NULLIF(?,''),NULLIF(?,0),'request',?,?)", tx.at, req.RID, req.Actor, req.Command, req.Ticket, req.Claim, result.Result, req.Detail); err != nil {
			return err
		}
		result.Effects = tx.effects
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	order := map[string]int{"worktree": 0, "outbox": 1, "github": 2}
	sort.SliceStable(result.Effects, func(i, j int) bool { return order[result.Effects[i].Kind] < order[result.Effects[j].Kind] })
	return result, nil
}

func (tx *Tx) AddEffect(effect Effect) { tx.effects = append(tx.effects, effect) }

// DryRun validates through the real write path without retaining writes or effects.
func (tx *Tx) DryRun(fn func() error) error {
	if _, err := tx.Exec("SAVEPOINT dry_run"); err != nil {
		return err
	}
	effects := len(tx.effects)
	err := fn()
	_, rollbackErr := tx.Exec("ROLLBACK TO dry_run")
	_, releaseErr := tx.Exec("RELEASE dry_run")
	tx.effects = tx.effects[:effects]
	return errors.Join(err, rollbackErr, releaseErr)
}

func (tx *Tx) Exec(query string, args ...any) (sql.Result, error) {
	return tx.conn.ExecContext(tx.ctx, query, args...)
}
func (tx *Tx) Query(query string, args ...any) (*sql.Rows, error) {
	return tx.conn.QueryContext(tx.ctx, query, args...)
}
func (tx *Tx) QueryRow(query string, args ...any) *sql.Row {
	return tx.conn.QueryRowContext(tx.ctx, query, args...)
}
func (tx *Tx) Outbox(agent, text, worktree, ticket string) error {
	var id int64
	err := tx.QueryRow("INSERT INTO outbox(agent,text,needs_worktree,created_at,ticket) VALUES(?,?,NULLIF(?,''),?,NULLIF(?,'')) RETURNING id", agent, text, worktree, tx.at, ticket).Scan(&id)
	if err == nil {
		tx.AddEffect(Effect{Kind: "outbox", OutboxID: id})
	}
	return err
}
func (tx *Tx) Taste(item, fork, pick, why string) error {
	_, err := tx.Exec("INSERT INTO taste(at,item,fork,pick,why) VALUES(?,NULLIF(?,''),?,?,?)", tx.at, item, fork, pick, why)
	return err
}
func (tx *Tx) Log(kind, result, detail string) error {
	r := tx.request
	_, err := tx.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES(?,?,?,NULLIF(?,''),NULLIF(?,0),?,?,?)", tx.at, r.Actor, r.Command, r.Ticket, r.Claim, kind, result, detail)
	return err
}
func (tx *Tx) Violation(detail string) error { return tx.Log("violation", "applied", detail) }

// CAS updates a ticket and its revision; assignments is trusted SQL with bound values.
func (tx *Tx) CAS(ticket string, rev int, assignments string, args ...any) error {
	args = append(args, ticket, rev)
	err := tx.QueryRow("UPDATE ticket SET "+assignments+", rev=rev+1 WHERE id=? AND rev=? RETURNING rev", args...).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return Retry{}
	}
	return err
}

func (tx *Tx) At() string               { return tx.at }
func (tx *Tx) Actor() string            { return tx.request.Actor }
func (tx *Tx) Context() context.Context { return tx.ctx }

func (s *Store) newTx(ctx context.Context, conn *sql.Conn, req Request) (*Tx, error) {
	c := s.Clock
	if c == nil {
		c = clock.Real{}
	}
	now, err := c.Now()
	if err != nil {
		return nil, err
	}
	return &Tx{conn: conn, ctx: ctx, request: req, at: now.UTC().Format(time.RFC3339)}, nil
}

// Bookkeep serializes side-effect metadata without adding a request log row.
func (s *Store) Bookkeep(ctx context.Context, req Request, fn func(*Tx) error) error {
	return s.immediate(ctx, func(conn *sql.Conn) error {
		tx, err := s.newTx(ctx, conn, req)
		if err != nil {
			return err
		}
		return fn(tx)
	})
}
func (s *Store) immediate(ctx context.Context, fn func(*sql.Conn) error) (err error) {
	defer func() { err = databaseError(err) }()
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	if err = fn(conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

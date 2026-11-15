package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/stilloo/jax/internal/store"
)

func reviewAssignment(id string, claim int) string {
	return fmt.Sprintf("review %s claim %d assigned; run jax whoami", id, claim)
}

// Requeue only the observed claim. A committed verdict or a newer claim wins.
func requeueReview(tx *store.Tx, id string, claim int) error {
	result, err := tx.Exec("UPDATE review_request SET state='queued',reviewer=NULL,assigned_at=NULL WHERE id=? AND state='assigned' AND review_claim=?", id, claim)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	_, err = tx.Exec("DELETE FROM outbox WHERE delivered_at IS NULL AND text=?", reviewAssignment(id, claim))
	return err
}

func requeueReviewer(tx *store.Tx, name string) error {
	type request struct {
		id    string
		claim int
	}
	var requests []request
	rows, err := tx.Query("SELECT id,review_claim FROM review_request WHERE reviewer=? AND state='assigned'", name)
	if err := eachRow(rows, err, func() error {
		var r request
		if err := rows.Scan(&r.id, &r.claim); err != nil {
			return err
		}
		requests = append(requests, r)
		return nil
	}); err != nil {
		return err
	}
	for _, r := range requests {
		if err := requeueReview(tx, r.id, r.claim); err != nil {
			return err
		}
	}
	return nil
}

func (f Factory) passReviews(ctx context.Context) error {
	resident, err := f.ResidentReviews(f.Store.DB)
	if err != nil || !resident {
		return err
	}
	return f.passStep(ctx, "reviews", func(tx *store.Tx) (string, error) {
		// The lifecycle log preserves down after runtime handles are cleaned up.
		var down bool
		if err := tx.QueryRow("SELECT COALESCE((SELECT command='down' FROM log WHERE kind='request' AND command IN ('up','down') AND result='applied' ORDER BY id DESC LIMIT 1),0)").Scan(&down); err != nil {
			return "", err
		}
		type request struct {
			id, set, family, subject string
			round                    int
		}
		var requests []request
		rows, err := tx.Query(`SELECT r.id,r.set_id,r.family,s.subject,s.round FROM review_request r JOIN review_set s ON s.id=r.set_id WHERE r.state='queued' AND s.state='open' ORDER BY s.requested_at,s.rowid,r.rowid`)
		if err := eachRow(rows, err, func() error {
			var r request
			if err := rows.Scan(&r.id, &r.set, &r.family, &r.subject, &r.round); err != nil {
				return err
			}
			requests = append(requests, r)
			return nil
		}); err != nil {
			return "", err
		}
		for _, r := range requests {
			best := ""
			preferred, restartable := false, false
			for _, config := range f.Config.Agents {
				config, err := appliedConfig(tx, config)
				if err != nil {
					return "", err
				}
				if config.Role != "reviewer" || config.Family != r.family {
					continue
				}
				a, err := readAgent(tx, config.Name)
				if err != nil {
					return "", err
				}
				var same, busy, pending, previous bool
				if err := tx.QueryRow(`SELECT
     EXISTS(SELECT 1 FROM review_request WHERE set_id=? AND reviewer=? AND state IN ('assigned','posted')),
     EXISTS(SELECT 1 FROM review_request WHERE reviewer=? AND state='assigned'),
     EXISTS(SELECT 1 FROM kv WHERE key=?) OR EXISTS(SELECT 1 FROM log WHERE actor=? AND kind='stop' AND json_extract(detail,'$.pending')=1) OR EXISTS(SELECT 1 FROM outbox WHERE agent=? AND delivered_at IS NULL AND instr(text,'You are '||agent||' in jax.')=1),
     EXISTS(SELECT 1 FROM review_request p JOIN review_set s ON s.id=p.set_id WHERE p.reviewer=? AND p.state='posted' AND s.subject=? AND s.round=? AND s.state<>'cancelled')`, r.set, a.Name, a.Name, "restart_pending:"+a.Name, a.Name, a.Name, a.Name, r.subject, r.round-1).Scan(&same, &busy, &pending, &previous); err != nil {
					return "", err
				}
				if a.Desired != "running" || same {
					continue
				}
				// Busy and temporarily unavailable sessions can serve the set later.
				restartable = true
				if a.Handle == "" || a.State == "exited" || a.StopFor != "" || busy || pending {
					continue
				}
				if best == "" || previous && !preferred {
					best, preferred = a.Name, previous
				}
			}
			if best != "" {
				var claim int
				err := tx.QueryRow("UPDATE review_request SET state='assigned',reviewer=?,review_claim=review_claim+1,assigned_at=? WHERE id=? AND state='queued' RETURNING review_claim", best, tx.At(), r.id).Scan(&claim)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return "", err
				}
				if err := tx.Outbox(best, reviewAssignment(r.id, claim), "", ""); err != nil {
					return "", err
				}
			} else if !restartable && !down {
				body := fmt.Sprintf("no live %s reviewer for %s", r.family, r.set)
				var exists bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM item WHERE kind='blocked' AND state='open' AND body=?)", body).Scan(&exists); err != nil {
					return "", err
				}
				if !exists {
					if _, err := addItem(tx, "blocked", "", body, false); err != nil {
						return "", err
					}
				}
			}
		}
		return "applied", nil
	})
}

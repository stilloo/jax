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

type queuedReview struct {
	id, set, family, subject, idea string
	round                          int
}

type reviewCandidate struct {
	agent                                      agentRow
	idea                                       sql.NullString
	same, busy, pending, rolePending, previous bool
}

func (c reviewCandidate) available() bool {
	return c.agent.Desired == "running" && c.agent.Handle != "" && c.agent.State != "exited" && c.agent.StopFor == "" && !c.same && !c.busy && !c.pending
}

func (c reviewCandidate) matches(r queuedReview) bool {
	return !c.idea.Valid || c.idea.String == r.idea
}

func (f Factory) reviewCandidates(tx *store.Tx, r queuedReview) ([]reviewCandidate, error) {
	var candidates []reviewCandidate
	for _, config := range f.Config.Agents {
		config, err := appliedConfig(tx, config)
		if err != nil {
			return nil, err
		}
		if config.Role != "reviewer" || config.Family != r.family {
			continue
		}
		a, err := readAgent(tx, config.Name)
		if err != nil {
			return nil, err
		}
		var same, busy, pending, rolePending, previous bool
		var idea sql.NullString
		if err := tx.QueryRow(`SELECT
     EXISTS(SELECT 1 FROM review_request WHERE set_id=? AND reviewer=? AND state IN ('assigned','posted')),
     EXISTS(SELECT 1 FROM review_request WHERE reviewer=? AND state='assigned'),
     EXISTS(SELECT 1 FROM kv WHERE key=?) OR EXISTS(SELECT 1 FROM log WHERE actor=? AND kind='stop' AND json_extract(detail,'$.pending')=1),
     EXISTS(SELECT 1 FROM outbox WHERE agent=? AND delivered_at IS NULL AND instr(text,'You are '||agent||' in jax.')=1),
     EXISTS(SELECT 1 FROM review_request p JOIN review_set s ON s.id=p.set_id WHERE p.reviewer=? AND p.state='posted' AND s.subject=? AND s.round=? AND s.round>0 AND s.state<>'cancelled'),
     (SELECT value FROM kv WHERE key=?)`, r.set, a.Name, a.Name, "restart_pending:"+a.Name, a.Name, a.Name, a.Name, r.subject, r.round-1, "session_idea:"+a.Name).Scan(&same, &busy, &pending, &rolePending, &previous, &idea); err != nil {
			return nil, err
		}
		candidates = append(candidates, reviewCandidate{a, idea, same, busy, pending, rolePending, previous})
	}
	return candidates, nil
}

// A queued request owns its pending idea restart until it is served or no longer needs one.
func (f Factory) pruneIdeaRestarts(tx *store.Tx) error {
	type restart struct{ key, name string }
	var restarts []restart
	rows, err := tx.Query("SELECT key,value FROM kv WHERE key LIKE 'review_restart:%'")
	if err := eachRow(rows, err, func() error {
		var restart restart
		if err := rows.Scan(&restart.key, &restart.name); err != nil {
			return err
		}
		restarts = append(restarts, restart)
		return nil
	}); err != nil {
		return err
	}
	for _, restart := range restarts {
		var r queuedReview
		err := tx.QueryRow(`SELECT r.id,r.set_id,r.family,s.subject,s.idea,s.round
   FROM review_request r JOIN review_set s ON s.id=r.set_id
   WHERE 'review_restart:'||r.id=? AND r.state='queued' AND s.state='open'
   AND EXISTS(SELECT 1 FROM kv WHERE key=? AND value='idea')`, restart.key, "restart_pending:"+restart.name).Scan(&r.id, &r.set, &r.family, &r.subject, &r.idea, &r.round)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		needed := false
		if err == nil {
			var stopFailed bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM log s JOIN agent a ON a.name=s.actor AND a.handle=json_extract(s.detail,'$.handle')
    WHERE s.actor=? AND s.kind='stop' AND json_extract(s.detail,'$.pending')=1 AND json_extract(s.detail,'$.failed')=1)`, restart.name).Scan(&stopFailed); err != nil {
				return err
			}
			candidates, err := f.reviewCandidates(tx, r)
			if err != nil {
				return err
			}
			for _, c := range candidates {
				// A failed stop still retries, but must not reserve the waiting request.
				if c.agent.Name == restart.name && c.agent.Desired == "running" && !stopFailed && !c.same && !c.matches(r) {
					needed = true
				}
			}
			for _, c := range candidates {
				if c.available() && !c.rolePending && c.matches(r) {
					needed = false
					break
				}
			}
		}
		if !needed {
			if _, err := tx.Exec("DELETE FROM kv WHERE key=?", restart.key); err != nil {
				return err
			}
		}
	}
	// A stop already sent to the runtime must finish through its durable retry path.
	_, err = tx.Exec(`DELETE FROM kv AS pending WHERE pending.key LIKE 'restart_pending:%' AND pending.value='idea'
  AND NOT EXISTS(SELECT 1 FROM kv r WHERE r.key LIKE 'review_restart:%' AND pending.key='restart_pending:'||r.value)
  AND NOT EXISTS(SELECT 1 FROM log WHERE pending.key='restart_pending:'||actor AND kind='stop' AND json_extract(detail,'$.pending')=1)`)
	return err
}

func (f Factory) passReviews(ctx context.Context) error {
	resident, err := f.ResidentReviews(f.Store.DB)
	if err != nil || !resident {
		return err
	}
	return f.passStep(ctx, "reviews", func(tx *store.Tx) (string, error) {
		// The lifecycle log preserves down after runtime handles are cleaned up.
		up, err := lifecycleUp(tx)
		if err != nil {
			return "", err
		}
		down := !up
		if err := f.pruneIdeaRestarts(tx); err != nil {
			return "", err
		}
		for _, config := range f.Config.Agents {
			config, err := appliedConfig(tx, config)
			if err != nil {
				return "", err
			}
			if config.Role != "reviewer" || down {
				continue
			}
			// Log order separates sessions that spawn and post in the same second,
			// and keeps cancelled verdicts in the context budget.
			if _, err := tx.Exec(`INSERT INTO kv(key,value)
     SELECT 'restart_pending:'||name,'review_cap' FROM agent
     WHERE name=? AND desired='running' AND handle IS NOT NULL AND last_state<>'exited' AND stop_for IS NULL
     AND NOT EXISTS(SELECT 1 FROM review_request WHERE reviewer=agent.name AND state='assigned')
     AND NOT EXISTS(SELECT 1 FROM log WHERE actor=agent.name AND kind='stop' AND json_extract(detail,'$.pending')=1)
     AND (SELECT count(*) FROM log p WHERE p.actor=agent.name AND p.kind='request' AND p.command='review post' AND p.result='applied'
          AND p.at>=agent.spawned_at AND p.id>COALESCE((SELECT MAX(id) FROM log WHERE actor=agent.name AND kind='spawn'),0))>=6
     ON CONFLICT(key) DO NOTHING`, config.Name); err != nil {
				return "", err
			}
		}
		var requests []queuedReview
		rows, err := tx.Query(`SELECT r.id,r.set_id,r.family,s.subject,s.idea,s.round FROM review_request r JOIN review_set s ON s.id=r.set_id WHERE r.state='queued' AND s.state='open' ORDER BY s.round=0,s.requested_at,s.rowid,r.rowid`)
		if err := eachRow(rows, err, func() error {
			var r queuedReview
			if err := rows.Scan(&r.id, &r.set, &r.family, &r.subject, &r.idea, &r.round); err != nil {
				return err
			}
			requests = append(requests, r)
			return nil
		}); err != nil {
			return "", err
		}
		for _, r := range requests {
			if r.round == 0 {
				var formal bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM review_request q JOIN review_set t ON t.id=q.set_id WHERE q.state='queued' AND t.state='open' AND t.round>0 AND q.family=?)", r.family).Scan(&formal); err != nil {
					return "", err
				}
				if formal {
					continue
				}
			}
			best := ""
			bestRank, fewestOpen := -1, 0
			restart, allDifferent, restartable := "", true, false
			candidates, err := f.reviewCandidates(tx, r)
			if err != nil {
				return "", err
			}
			var restarting bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM kv WHERE key=?)", "review_restart:"+r.id).Scan(&restarting); err != nil {
				return "", err
			}
			for _, c := range candidates {
				a, idea := c.agent, c.idea
				if a.Desired != "running" || c.same {
					continue
				}
				// Busy and temporarily unavailable sessions can serve the set later.
				restartable = true
				if !c.available() {
					continue
				}
				if idea.Valid && idea.String != r.idea {
					if !a.idle() {
						continue
					}
					var open int
					if err := tx.QueryRow("SELECT count(*) FROM review_set WHERE idea=? AND round>0 AND state='open'", idea.String).Scan(&open); err != nil {
						return "", err
					}
					if restart == "" || open < fewestOpen {
						restart, fewestOpen = a.Name, open
					}
					continue
				}
				// A fresh session awaiting its role doorbell needs no further restart.
				allDifferent = false
				if c.rolePending {
					continue
				}
				rank := 0
				if idea.Valid {
					rank = 1
				}
				if c.previous {
					rank = 2
				}
				if rank > bestRank {
					best, bestRank = a.Name, rank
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
				if _, err := tx.Exec("INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING", "session_idea:"+best, r.idea); err != nil {
					return "", err
				}
				if err := tx.Outbox(best, reviewAssignment(r.id, claim), "", ""); err != nil {
					return "", err
				}
			} else if r.round > 0 && restart != "" && allDifferent && !restarting && !down {
				if err := setKV(tx, "restart_pending:"+restart, "idea"); err != nil {
					return "", err
				}
				if err := setKV(tx, "review_restart:"+r.id, restart); err != nil {
					return "", err
				}
			} else if r.round > 0 && !restartable && !down {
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
		return "applied", f.pruneIdeaRestarts(tx)
	})
}

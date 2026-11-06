package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/gh"
	backend "github.com/stilloo/jax/internal/runtime"
	"github.com/stilloo/jax/internal/store"
)

func (f Factory) Pass(ctx context.Context, rid string, out io.Writer) error {
	file, err := os.OpenFile(filepath.Join(filepath.Dir(f.Store.Path), "pass.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if err == syscall.EWOULDBLOCK {
			fmt.Fprintln(out, "pass already running")
			return nil
		}
		return err
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	if err := f.passMerges(ctx); err != nil {
		return err
	}
	if err := f.passRepairs(ctx); err != nil {
		return err
	}
	f.passCrash("after-repairs")
	if err := f.passAgents(ctx); err != nil {
		return err
	}
	if err := f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass"}, func(tx *store.Tx) error {
		if _, err := tx.Exec("INSERT INTO log(at,actor,command,kind,result,detail) SELECT ?,'pass','pass','stop','applied',stop_for FROM agent WHERE stop_for IS NOT NULL ORDER BY name", tx.At()); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE agent SET stop_for=NULL WHERE stop_for IS NOT NULL")
		return err
	}); err != nil {
		return err
	}
	if err := f.passNudges(ctx); err != nil {
		return err
	}
	if err := f.passAssign(ctx); err != nil {
		return err
	}
	if err := f.Export(ctx); err != nil {
		if err := f.passFailure(ctx, "export", err); err != nil {
			return err
		}
	}
	_, err = f.Store.Write(ctx, store.Request{Actor: "pass", Command: "pass", RID: rid}, func(tx *store.Tx) (string, error) {
		_, err := tx.Exec("INSERT INTO kv(key,value) VALUES('last_pass_at',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", tx.At())
		return "applied", err
	})
	if err == nil {
		fmt.Fprintln(out, "applied")
	}
	return err
}
func (f Factory) passCrash(point string) {
	if f.Config.TestClock && os.Getenv("JAX_TEST_CRASH") == point {
		os.Exit(86)
	}
}
func (f Factory) passFailure(ctx context.Context, detail string, cause error) error {
	return f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass"}, func(tx *store.Tx) error { return tx.Log("side_effect", "failed:"+cause.Error(), detail) })
}
func (f Factory) passMerges(ctx context.Context) error {
	type claimPR struct {
		ticket    string
		claim, pr int
	}
	var claims []claimPR
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT a.ticket,a.claim,a.pr FROM assignment AS a JOIN ticket AS t ON t.id=a.ticket WHERE a.pr IS NOT NULL AND a.pr_merged_seen=0 AND t.status NOT IN ('merged','cancelled') ORDER BY a.ticket,a.claim")
	if err := eachRow(rows, err, func() error {
		var c claimPR
		err := rows.Scan(&c.ticket, &c.claim, &c.pr)
		claims = append(claims, c)
		return err
	}); err != nil {
		return err
	}
	for _, c := range claims {
		pr, err := gh.View(ctx, f.Store.RepoPath, c.pr)
		if err != nil {
			if err := f.passFailure(ctx, fmt.Sprintf("gh pr view %d", c.pr), err); err != nil {
				return err
			}
			continue
		}
		if pr.State != "MERGED" {
			continue
		}
		req := store.Request{Actor: "pass", Command: "pass merge", Ticket: c.ticket, Claim: c.claim}
		result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
			t, err := ReadTicket(tx, c.ticket)
			if err != nil {
				return "", err
			}
			var seen, number int
			if err := tx.QueryRow("SELECT pr_merged_seen,pr FROM assignment WHERE ticket=? AND claim=?", c.ticket, c.claim).Scan(&seen, &number); err != nil {
				return "", err
			}
			if seen != 0 || number != c.pr || t.Status == "merged" || t.Status == "cancelled" {
				return "no-op", nil
			}
			detail := fmt.Sprintf("%s/c%d PR #%d merged", c.ticket, c.claim, c.pr)
			if t.Claim == c.claim {
				var passed int
				if err := tx.QueryRow("SELECT count(*) FROM log WHERE kind='gate' AND ticket=? AND claim=? AND result='pass' AND json_extract(detail,'$.pr')=? AND json_extract(detail,'$.head')=?", c.ticket, c.claim, c.pr, pr.HeadRefOID).Scan(&passed); err != nil {
					return "", err
				}
				if !t.DonePR.Valid || t.DonePR.Int64 != int64(c.pr) || !t.DoneSHA.Valid || t.DoneSHA.String != pr.HeadRefOID || !t.DoneSpec.Valid || !t.DoneFamily.Valid || passed == 0 {
					if err := tx.Log("violation", "merged_ungated", detail); err != nil {
						return "", err
					}
				}
				if err := tx.CAS(c.ticket, t.Rev, "status='merged', updated_at=?", tx.At()); err != nil {
					return "", err
				}
			} else {
				if err := tx.Log("violation", "old_claim_merged", detail); err != nil {
					return "", err
				}
				if _, err := addItem(tx, "old_claim_merged", c.ticket, detail, false); err != nil {
					return "", err
				}
			}
			if _, err := tx.Exec("UPDATE assignment SET pr_merged_seen=1 WHERE ticket=? AND claim=?", c.ticket, c.claim); err != nil {
				return "", err
			}
			others, err := tx.Query("SELECT id,owner,claim FROM ticket WHERE status='done' AND owner IS NOT NULL AND owner<>'' AND id<>?", c.ticket)
			return "applied", eachRow(others, err, func() error {
				var id, owner string
				var claim int
				if err := others.Scan(&id, &owner, &claim); err != nil {
					return err
				}
				return tx.Outbox(owner, fmt.Sprintf("%s: %s merged, merge main and resubmit", id, c.ticket), fmt.Sprintf("%s/c%d", id, claim))
			})
		})
		if err != nil {
			return err
		}
		f.AfterCommit(ctx, req, result.Effects)
		f.passCrash("after-merge")
	}
	return nil
}
func (f Factory) passRepairs(ctx context.Context) error {
	rows, err := f.Store.DB.QueryContext(ctx, `SELECT 'worktree' AS kind,t.id,a.claim,0 AS outbox_id,(a.pr_merged_seen=1 OR t.status='merged')
        FROM ticket AS t JOIN assignment AS a ON a.ticket=t.id
        WHERE a.pr_merged_seen=1 OR t.status='merged' OR (a.claim=t.claim AND t.status NOT IN ('merged','cancelled'))
        UNION ALL SELECT 'outbox','',0,id,0 FROM outbox WHERE delivered_at IS NULL AND attempts<5
        ORDER BY kind DESC,outbox_id`)
	var effects []store.Effect
	if err := eachRow(rows, err, func() error {
		var e store.Effect
		var remove bool
		if err := rows.Scan(&e.Kind, &e.Ticket, &e.Claim, &e.OutboxID, &remove); err != nil {
			return err
		}
		if !remove {
			effects = append(effects, e)
			return nil
		}
		if worktreeExists(f.Worktree(e.Ticket, e.Claim)) {
			if _, err := repoGit(ctx, f.Store.RepoPath, "worktree", "remove", f.Worktree(e.Ticket, e.Claim)); err != nil {
				return f.passFailure(ctx, "worktree remove "+e.Ticket, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	f.AfterCommit(ctx, store.Request{Actor: "pass", Command: "pass repair"}, effects)
	return nil
}
func (f Factory) passAgents(ctx context.Context) error {
	req := store.Request{Actor: "pass", Command: "pass agents"}
	if err := f.Store.Bookkeep(ctx, req, f.EnsureAgents); err != nil {
		return err
	}
	for _, a := range f.Config.Agents {
		var desired string
		var handle sql.NullString
		var gen int
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT desired,handle,spawn_gen FROM agent WHERE name=?", a.Name).Scan(&desired, &handle, &gen); err != nil {
			return err
		}
		if desired != "running" {
			continue
		}
		if handle.Valid && handle.String != "" {
			var status contract.StatusResp
			callErr := backend.Call(ctx, f.Config.Runtime, "status", contract.StatusReq{Handle: handle.String}, &status)
			if callErr != nil {
				status.State = contract.StateUnknown
			}
			if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
				if _, err := tx.Exec("UPDATE agent SET last_state=?,last_state_at=? WHERE name=?", status.State, tx.At(), a.Name); err != nil {
					return err
				}
				if status.State == contract.StateExited {
					_, err := tx.Exec("UPDATE agent SET handle=NULL,spawn_gen=spawn_gen+1,restarts=restarts+1 WHERE name=?", a.Name)
					return err
				}
				return nil
			}); err != nil {
				return err
			}
			if callErr != nil {
				if err := f.passFailure(ctx, "runtime status "+a.Name, callErr); err != nil {
					return err
				}
				continue
			}
			if status.State != contract.StateExited {
				continue
			}
			gen++
		}
		home := filepath.Join(f.Store.Home, "homes", f.Store.Key, a.Name)
		if err := os.MkdirAll(home, 0700); err != nil {
			if err := f.passFailure(ctx, "agent home "+a.Name, err); err != nil {
				return err
			}
			continue
		}
		env := map[string]string{}
		for k, v := range a.Env {
			env[k] = v
		}
		env["JAX_AGENT"] = a.Name
		var spawned contract.SpawnResp
		if err := backend.Call(ctx, f.Config.Runtime, "spawn", contract.SpawnReq{Name: fmt.Sprintf("jax-%s-%s-g%d", f.Store.Key, a.Name, gen), Cwd: home, Argv: a.CLI, Env: env, TrustPaths: []string{home, filepath.Join(f.Store.Home, "worktrees", f.Store.Key)}}, &spawned); err != nil {
			if err := f.passFailure(ctx, "runtime spawn "+a.Name, err); err != nil {
				return err
			}
			continue
		}
		f.passCrash("after-spawn")
		if err := f.Store.Bookkeep(ctx, req, func(tx *store.Tx) error {
			_, err := tx.Exec("UPDATE agent SET handle=?,spawned_at=?,family=? WHERE name=? AND handle IS NULL AND spawn_gen=?", spawned.Handle, tx.At(), a.Family, a.Name, gen)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}
func (f Factory) passNudges(ctx context.Context) error {
	for _, a := range f.Config.Agents {
		req := store.Request{Actor: "pass", Command: "pass nudge"}
		result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
			var state sql.NullString
			var nudged sql.NullString
			if err := tx.QueryRow("SELECT last_state,nudged_at FROM agent WHERE name=?", a.Name).Scan(&state, &nudged); err != nil {
				return "", err
			}
			if state.String != contract.StateIdle {
				return "no-op", nil
			}
			now, _ := time.Parse(time.RFC3339, tx.At())
			if nudged.Valid {
				at, err := time.Parse(time.RFC3339, nudged.String)
				if err != nil {
					return "", err
				}
				if at.Add(15 * time.Minute).After(now) {
					return "no-op", nil
				}
			}
			var id, status string
			var claim, version int
			err := tx.QueryRow(`SELECT t.id,t.claim,t.status,(SELECT COALESCE(MAX(version),0) FROM spec)
                FROM ticket AS t WHERE t.owner=? AND (t.status='assigned' OR (t.status='in_progress' AND EXISTS(
                    SELECT 1 FROM spec AS s WHERE s.version>t.spec_read AND EXISTS(
                        SELECT 1 FROM json_each(s.affects) WHERE value IN (t.id,'*')))))
                ORDER BY t.rowid LIMIT 1`, a.Name).Scan(&id, &claim, &status, &version)
			if errors.Is(err, sql.ErrNoRows) {
				return "no-op", nil
			}
			if err != nil {
				return "", err
			}
			text := fmt.Sprintf("%s assigned, claim %d; run jax whoami", id, claim)
			gate := fmt.Sprintf("%s/c%d", id, claim)
			if status == "in_progress" {
				text = fmt.Sprintf("%s: spec v%d, reread", id, version)
				gate = ""
			}
			if err := tx.Outbox(a.Name, text, gate); err != nil {
				return "", err
			}
			_, err = tx.Exec("UPDATE agent SET nudged_at=? WHERE name=?", tx.At(), a.Name)
			return "applied", err
		})
		if err != nil {
			return err
		}
		f.AfterCommit(ctx, req, result.Effects)
	}
	return nil
}
func (f Factory) passAssign(ctx context.Context) error {
	for _, a := range f.Config.Agents {
		if a.Role != "worker" {
			continue
		}
		var id string
		err := f.Store.DB.QueryRowContext(ctx, "SELECT t.id FROM ticket AS t JOIN agent ON agent.name=? WHERE "+availableSQL+" AND t.status='open' AND NOT EXISTS(SELECT 1 FROM json_each(t.deps) AS d LEFT JOIN ticket AS dep ON dep.id=d.value WHERE COALESCE(dep.status,'')<>'merged') ORDER BY t.rowid LIMIT 1", a.Name, true, true).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		base, err := f.PrepareAssign(ctx, id)
		base.Err = err
		req := store.Request{Actor: "pass", Command: "assign", Ticket: id}
		result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
			t, err := ReadTicket(tx, id)
			if err != nil {
				return "", err
			}
			if ok, _ := Allowed(Actor{"pass", "pass"}, "assign", PermissionArgs{TicketStatus: t.Status}); !ok {
				return "", store.Rejected{Reason: "ticket is not open"}
			}
			return f.Assign(tx, id, a.Name, base)
		})
		if err != nil {
			if err := f.passFailure(ctx, "assign "+id, err); err != nil {
				return err
			}
			continue
		}
		f.AfterCommit(ctx, req, result.Effects)
	}
	return nil
}

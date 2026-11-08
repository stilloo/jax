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
	type claimRef struct {
		ticket, ref, head, base, live string
		claim                         int
	}
	var claims, open []claimRef
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT a.ticket,a.claim,COALESCE(a.ref,CAST(a.pr AS TEXT)),COALESCE(a.head,''),a.base_sha FROM assignment AS a JOIN ticket AS t ON t.id=a.ticket WHERE COALESCE(a.ref,CAST(a.pr AS TEXT)) IS NOT NULL AND a.pr_merged_seen=0 AND t.status NOT IN ('merged','cancelled') ORDER BY a.ticket,a.claim")
	if err := eachRow(rows, err, func() error {
		var c claimRef
		err := rows.Scan(&c.ticket, &c.claim, &c.ref, &c.head, &c.base)
		claims = append(claims, c)
		return err
	}); err != nil {
		return err
	}
	for _, c := range claims {
		var landed contract.ForgeLandedResp
		f.forge(ctx, "landed", contract.ForgeLandedReq{Repo: f.Store.RepoPath, Ref: c.ref, Head: c.head, Base: c.base}, &landed)
		if landed.State == "unknown" {
			if err := f.passFailure(ctx, "forge landed "+c.ref, errors.New(landed.Detail)); err != nil {
				return err
			}
		}
		if landed.State == "open" {
			c.live = landed.Head
			open = append(open, c)
			continue
		}
		if landed.State != "landed" && landed.State != "closed" {
			continue
		}
		req := store.Request{Actor: "pass", Command: "pass merge", Ticket: c.ticket, Claim: c.claim}
		result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
			t, err := ReadTicket(tx, c.ticket)
			if err != nil {
				return "", err
			}
			var seen int
			var ref, head string
			if err := tx.QueryRow("SELECT pr_merged_seen,COALESCE(ref,CAST(pr AS TEXT)),COALESCE(head,'') FROM assignment WHERE ticket=? AND claim=?", c.ticket, c.claim).Scan(&seen, &ref, &head); err != nil {
				return "", err
			}
			if seen != 0 || ref != c.ref || head != c.head || t.Status == "merged" || t.Status == "cancelled" {
				return "no-op", nil
			}
			if landed.State == "closed" {
				if t.Claim != c.claim {
					return "no-op", nil
				}
				body := fmt.Sprintf("%s/c%d: ref %s closed", c.ticket, c.claim, c.ref)
				var count int
				if err := tx.QueryRow("SELECT count(*) FROM item WHERE ticket=? AND kind='ref_closed' AND state='open' AND substr(body,1,instr(body,':'))=?", c.ticket, fmt.Sprintf("%s/c%d:", c.ticket, c.claim)).Scan(&count); err != nil {
					return "", err
				}
				if count > 0 {
					return "no-op", nil
				}
				_, err := addItem(tx, "ref_closed", c.ticket, body, false)
				return "applied", err
			}
			detail := fmt.Sprintf("%s/c%d ref %s merged", c.ticket, c.claim, c.ref)
			if t.Claim == c.claim {
				var passed int
				if err := tx.QueryRow("SELECT count(*) FROM log WHERE kind='gate' AND ticket=? AND claim=? AND result='pass' AND json_extract(detail,'$.ref')=? AND json_extract(detail,'$.head')=?", c.ticket, c.claim, c.ref, landed.Head).Scan(&passed); err != nil {
					return "", err
				}
				if !t.DoneRef.Valid || t.DoneRef.String != c.ref || !t.DoneSHA.Valid || t.DoneSHA.String != landed.Head || !t.DoneSpec.Valid || !t.DoneFamily.Valid || landed.Head != c.head || passed == 0 {
					if err := tx.Log("violation", "merged_ungated", detail); err != nil {
						return "", err
					}
				}
				if err := tx.CAS(c.ticket, t.Rev, "status='merged', updated_at=?", tx.At()); err != nil {
					return "", err
				}
			} else {
				carried := false
				bases, err := tx.Query("SELECT base_sha FROM assignment WHERE ticket=? AND claim>?", c.ticket, c.claim)
				if err := eachRow(bases, err, func() error {
					var base string
					if err := bases.Scan(&base); err != nil {
						return err
					}
					if base == landed.Head {
						carried = true
					} else if _, err := repoGit(ctx, f.Store.RepoPath, "merge-base", "--is-ancestor", "--", landed.Head, base); err == nil {
						carried = true
					}
					return nil
				}); err != nil {
					return "", err
				}
				if carried {
					return "no-op", nil
				}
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
				return tx.Outbox(owner, fmt.Sprintf("%s: %s merged, merge main and resubmit", id, c.ticket), fmt.Sprintf("%s/c%d", id, claim), id)
			})
		})
		if err != nil {
			return err
		}
		f.AfterCommit(ctx, req, result.Effects)
		if result.Result == "applied" && landed.State == "landed" {
			f.passCrash("after-merge")
		}
	}
	for _, c := range open {
		t, err := ReadTicket(f.Store.DB, c.ticket)
		if err != nil {
			return err
		}
		if t.Status != "done" || t.Claim != c.claim || t.DoneRef.String != c.ref || t.DoneSHA.String != c.head {
			continue
		}
		var checks contract.ForgeChecksResp
		f.forge(ctx, "checks", contract.ForgeChecksReq{Repo: f.Store.RepoPath, Ref: c.ref, Head: c.live}, &checks)
		if checks.State == "unknown" {
			if err := f.passFailure(ctx, "forge checks "+c.ref, errors.New(checks.Detail)); err != nil {
				return err
			}
		}
		if checks.State != "red" {
			continue
		}
		req := store.Request{Actor: "pass", Command: "pass checks", Ticket: c.ticket, Claim: c.claim}
		result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
			current, err := ReadTicket(tx, c.ticket)
			if err != nil {
				return "", err
			}
			var count int
			if err := tx.QueryRow("SELECT count(*) FROM log WHERE ticket=? AND kind='checks_red' AND detail=?", c.ticket, c.live).Scan(&count); err != nil {
				return "", err
			}
			if count > 0 || current.Status != "done" || current.Claim != c.claim || current.DoneRef.String != c.ref || current.DoneSHA.String != c.head {
				return "no-op", nil
			}
			if err := tx.Log("checks_red", "applied", c.live); err != nil {
				return "", err
			}
			return "applied", tx.Outbox(current.Owner, fmt.Sprintf("%s: checks red, fix in %s", c.ticket, f.Worktree(c.ticket, c.claim)), fmt.Sprintf("%s/c%d", c.ticket, c.claim), c.ticket)
		})
		if err != nil {
			return err
		}
		f.AfterCommit(ctx, req, result.Effects)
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
		var handle, lastState sql.NullString
		var gen int
		if err := f.Store.DB.QueryRowContext(ctx, "SELECT desired,handle,spawn_gen,last_state FROM agent WHERE name=?", a.Name).Scan(&desired, &handle, &gen, &lastState); err != nil {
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
			lastState.String = contract.StateExited
			gen++
		}
		home := filepath.Join(f.Store.Home, "homes", f.Store.Key, a.Name)
		if err := os.MkdirAll(home, 0700); err != nil {
			if err := f.passFailure(ctx, "agent home "+a.Name, err); err != nil {
				return err
			}
			continue
		}
		if err := WriteHookConfigs(f.Store.Key, a.Name); err != nil {
			if err := f.passFailure(ctx, "hook configs "+a.Name, err); err != nil {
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
			var boundary int64
			if err := tx.QueryRow("SELECT COALESCE(MAX(id),0) FROM log WHERE kind='spawn' AND actor=?", a.Name).Scan(&boundary); err != nil {
				return err
			}
			result, err := tx.Exec("UPDATE agent SET handle=?,spawned_at=?,family=? WHERE name=? AND handle IS NULL AND spawn_gen=?", spawned.Handle, tx.At(), a.Family, a.Name, gen)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil || count == 0 {
				return err
			}
			if _, err := tx.Exec("INSERT INTO log(at,actor,command,kind,result,detail) VALUES(?,?,'pass agents','spawn','applied',?)", tx.At(), a.Name, spawned.Handle); err != nil {
				return err
			}
			if lastState.String == contract.StateExited {
				return replayDoorbells(tx, a.Name, boundary)
			}
			return nil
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
			var state, hook sql.NullString
			var nudged sql.NullString
			if err := tx.QueryRow("SELECT last_state,last_hook,nudged_at FROM agent WHERE name=?", a.Name).Scan(&state, &hook, &nudged); err != nil {
				return "", err
			}
			if state.String != contract.StateIdle && !(state.String == contract.StateUnsupported && hook.String == "stop") {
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
			if err := tx.Outbox(a.Name, text, gate, id); err != nil {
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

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
	unlock, err := f.LifecycleLock(ctx, "pass")
	if err != nil {
		if err == syscall.EWOULDBLOCK {
			fmt.Fprintln(out, "pass already running")
			return nil
		}
		return err
	}
	defer unlock()

	window, err := f.beginPass(ctx)
	if err != nil {
		return err
	}
	f.window = &window
	agents := func(ctx context.Context) error { _, err := f.passAgents(ctx); return err }
	steps := []func(context.Context) error{f.passAutoMerges, f.passMerges, f.passRepairs, agents, f.passReviews, f.passPushes, f.passProgress, f.passStops, f.passMessages}
	if !window.Wake {
		steps = append(steps, f.passNudges)
	}
	steps = append(steps, f.passBudgets, f.passAssign, f.passScheduler, f.passDispatcher)
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return err
		}
	}
	if err := f.Export(ctx); err != nil {
		if err := f.passFailure(ctx, "export", err); err != nil {
			return err
		}
	} else if err := f.passExportPush(ctx); err != nil {
		return err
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
		f.forge(ctx, "landed", contract.ForgeLandedReq{Repo: f.Store.RepoPath, Ref: c.ref, Base: c.base}, &landed)
		if landed.State == "open" && c.head != "" && landed.Head != c.head {
			f.forge(ctx, "landed", contract.ForgeLandedReq{Repo: f.Store.RepoPath, Ref: c.ref, Head: c.head, Base: c.base}, &landed)
		}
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
				gated := false
				gates, err := tx.Query("SELECT json_extract(detail,'$.head') FROM log WHERE kind='gate' AND ticket=? AND claim=? AND result='pass' AND COALESCE(json_extract(detail,'$.head'),'')<>'' ORDER BY id DESC", c.ticket, c.claim)
				if err := eachRow(gates, err, func() error {
					var head string
					if err := gates.Scan(&head); err != nil {
						return err
					}
					if !gated {
						var gate contract.ForgeLandedResp
						f.forge(ctx, "landed", contract.ForgeLandedReq{Repo: f.Store.RepoPath, Ref: c.ref, Head: head, Base: c.base}, &gate)
						gated = gate.State == "landed"
					}
					return nil
				}); err != nil {
					return "", err
				}
				if !gated {
					if err := tx.Log("violation", "merged_ungated", detail); err != nil {
						return "", err
					}
					if _, err := addItem(tx, "merged_ungated", c.ticket, detail, false); err != nil {
						return "", err
					}
				}
				if err := cancelTicketSets(tx, c.ticket, "ticket merged"); err != nil {
					return "", err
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
			others, err := tx.Query("SELECT t.id,t.owner,t.claim,COALESCE(t.done_ref,CAST(t.done_pr AS TEXT),''),COALESCE(t.done_head_sha,''),a.base_sha FROM ticket t JOIN assignment a ON a.ticket=t.id AND a.claim=t.claim WHERE t.status='done' AND t.owner IS NOT NULL AND t.owner<>'' AND t.id<>?", c.ticket)
			return "applied", eachRow(others, err, func() error {
				var id, owner, ref, head, base string
				var claim int
				if err := others.Scan(&id, &owner, &claim, &ref, &head, &base); err != nil {
					return err
				}
				if ref != "" && head != "" {
					var other contract.ForgeLandedResp
					f.forge(ctx, "landed", contract.ForgeLandedReq{Repo: f.Store.RepoPath, Ref: ref, Head: head, Base: base}, &other)
					if other.State == "landed" {
						return nil
					}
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
	f.passCrash("after-repairs")
	return nil
}
func (f Factory) passAgents(ctx context.Context) ([]error, error) {
	return f.passAgentPool(ctx, false)
}
func (f Factory) passAgentPool(ctx context.Context, timerOnly bool) (warnings []error, err error) {
	if timerOnly {
		f.Config.Agents = nil
	}
	if err = f.releaseTrust(ctx); err != nil {
		if stopError(err) != nil {
			return nil, err
		}
		warnings = append(warnings, err)
	}
	if err = f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass agents"}, f.EnsureAgents); err != nil {
		return nil, err
	}
	if err := f.passConfigs(ctx); err != nil {
		return nil, err
	}
	resident, err := f.ResidentReviews(f.Store.DB)
	if err != nil {
		return nil, err
	}
	agents := append([]AgentConfig(nil), f.Config.Agents...)
	if !timerOnly {
		disabled, err := f.retireUnusedAgents(ctx)
		if err != nil {
			return nil, err
		}
		configured := map[string]bool{}
		for _, a := range agents {
			configured[a.Name] = true
		}
		for _, a := range disabled {
			if !configured[a.Name] {
				agents = append(agents, a)
			}
		}
	}
	var timer bool
	if err = f.Store.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent WHERE name='timer')").Scan(&timer); err != nil {
		return nil, err
	}
	if timer {
		agents = append(agents, AgentConfig{Name: "timer"})
	}
	// Retire hung sessions before spawning so their replacement starts in this pass.
	for _, config := range agents {
		if err := f.repairOrphanStops(ctx, config.Name); err != nil {
			if stopError(err) != nil {
				return warnings, err
			}
			warnings = append(warnings, err)
			continue
		}
		a, err := readAgent(f.Store.DB, config.Name)
		if err != nil {
			return warnings, err
		}
		ready, err := f.pollAgent(ctx, a)
		if err == nil && !ready && a.Name == "timer" && a.Handle == "" && a.Desired == "running" {
			warnings = append(warnings, fmt.Errorf("runtime spawn timer restart limited"))
		}
		if err == nil && ready && (config.Role != "reviewer" || resident) {
			err = f.spawnAgent(ctx, config)
		}
		if err != nil {
			if stopError(err) != nil {
				return warnings, err
			}
			warnings = append(warnings, err)
		}
	}
	return warnings, nil
}
func (f Factory) spawnAgent(ctx context.Context, a AgentConfig) error {
	current, err := readAgent(f.Store.DB, a.Name)
	if err != nil {
		return err
	}
	home := filepath.Join(f.Store.Home, "homes", f.Store.Key, a.Name)
	if err := os.MkdirAll(home, 0700); err != nil {
		return f.agentFailure(ctx, "agent home "+a.Name, err)
	}
	if a.Name != "timer" {
		if err := f.ensureAgentCheckout(ctx, a.Name, home); err != nil {
			return f.agentFailure(ctx, "agent checkout "+a.Name, err)
		}
	}
	if a.Name != "timer" {
		if err := f.prepareProfile(ctx, a); err != nil {
			return f.agentFailure(ctx, "profile config "+a.Name, err)
		}
	}
	if err := f.writeAgentHookConfigs(ctx, a.Name); err != nil {
		return f.agentFailure(ctx, "hook configs "+a.Name, err)
	}
	roles := filepath.Join(filepath.Dir(f.Store.Path), "roles")
	if err := writeRoleFiles(roles); err != nil {
		return f.agentFailure(ctx, "role files "+a.Name, err)
	}
	if a.RoleFile != "" {
		if _, err := os.ReadFile(a.RoleFile); err != nil {
			return f.agentFailure(ctx, "role file "+a.Name, err)
		}
	}
	var spawn contract.SpawnReq
	if a.Name == "timer" {
		spawn, err = f.timerRequest(current.Gen)
	} else {
		spawn, err = f.spawnRequest(a, current.Gen, home)
	}
	if err != nil {
		return f.agentFailure(ctx, "trust "+a.Name, err)
	}
	var spawned contract.SpawnResp
	if err := backend.Call(ctx, f.Config.Runtime, "spawn", spawn, &spawned); err != nil {
		return f.agentFailure(ctx, "runtime spawn "+a.Name, err)
	}
	f.passCrash("after-spawn")
	adopted := false
	req := store.Request{Actor: "pass", Command: "pass agents"}
	result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
		var boundary int64
		if err := tx.QueryRow("SELECT COALESCE(MAX(id),0) FROM log WHERE kind='spawn' AND actor=?", a.Name).Scan(&boundary); err != nil {
			return "", err
		}
		err := tx.QueryRow("UPDATE agent SET handle=?,spawned_at=?,family=?,last_state='unknown',last_hook=NULL,last_hook_at=NULL WHERE name=? AND handle IS NULL AND spawn_gen=? AND desired='running' RETURNING 1", spawned.Handle, tx.At(), a.Family, a.Name, current.Gen).Scan(&adopted)
		if errors.Is(err, sql.ErrNoRows) {
			return "no-op", nil
		}
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec("DELETE FROM kv WHERE key=?", "restart_pending:"+a.Name); err != nil {
			return "", err
		}
		if a.Role == "reviewer" {
			if _, err := tx.Exec("DELETE FROM kv WHERE key=?", "session_idea:"+a.Name); err != nil {
				return "", err
			}
			if _, err := tx.Exec("DELETE FROM kv WHERE key LIKE 'review_restart:%' AND value=?", a.Name); err != nil {
				return "", err
			}
		}
		if a.Name != "timer" {
			if err := applySpawnConfig(tx, a); err != nil {
				return "", err
			}
		}
		if _, err := event(tx, a.Name, "spawn", "", 0, spawned.Handle); err != nil {
			return "", err
		}
		if a.Name == "timer" {
			return "applied", setKV(tx, "timer_handle", spawned.Handle)
		}
		applied, err := appliedConfig(tx, a)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec("DELETE FROM outbox WHERE agent=? AND delivered_at IS NULL AND text LIKE ?", a.Name, "You are "+a.Name+" in jax.%"); err != nil {
			return "", err
		}
		roleText := filepath.Join(roles, applied.Role+".md")
		if applied.RoleFile != "" {
			roleText = applied.RoleFile
		}
		if err := tx.Outbox(a.Name, fmt.Sprintf("You are %s in jax. Read %s, then run jax whoami", a.Name, roleText), "", ""); err != nil {
			return "", err
		}
		return "applied", replayDoorbells(tx, a.Name, boundary)
	})
	if err != nil {
		if _, cleanupErr := f.stopSession(ctx, a.Name, spawned.Handle, "", "unadopted", 0); stopError(cleanupErr) != nil {
			_ = f.passFailure(ctx, "unadopted "+a.Name, cleanupErr)
		}
		return err
	}
	if !adopted {
		_, err = f.stopSession(ctx, a.Name, spawned.Handle, "", "unadopted", 0)
	} else {
		if warnings := f.AfterCommit(ctx, req, result.Effects); len(warnings) > 0 {
			err = stopFailure{warnings[0]}
		}
	}
	return err
}

func (f Factory) passNudges(ctx context.Context) error {
	w, err := f.times(ctx)
	if err != nil || w.Wake {
		return err
	}
	for _, a := range f.Config.Agents {
		if err := f.passStep(ctx, "nudge", func(tx *store.Tx) (string, error) {
			var state, hook sql.NullString
			var nudged sql.NullString
			if err := tx.QueryRow("SELECT last_state,last_hook,nudged_at FROM agent WHERE name=?", a.Name).Scan(&state, &hook, &nudged); err != nil {
				return "", err
			}
			if state.String != contract.StateIdle && !(state.String == contract.StateUnsupported && hook.String == "stop") {
				return "no-op", nil
			}
			now, _ := time.Parse(time.RFC3339, tx.At())
			if at := later(parsed(nudged.String), w.Floor); !at.IsZero() && now.Sub(at) < 15*time.Minute {
				return "no-op", nil
			}

			var id, status string
			var claim, version int
			err := tx.QueryRow(`SELECT t.id,t.claim,t.status,(SELECT COALESCE(MAX(version),0) FROM spec)
                FROM ticket AS t WHERE t.owner=? AND (t.status='assigned' OR (t.status='in_progress' AND NOT `+freshSQL+`))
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
		}); err != nil {
			return err
		}
	}
	return nil
}
func (f Factory) passAssign(ctx context.Context) error {
	mode, err := scheduleMode(f.Store.DB)
	if err != nil {
		return err
	}
	agentMode := mode == "agent"
	live := true
	if agentMode {
		running := false
		if err := f.passStep(ctx, "scheduler liveness", func(tx *store.Tx) (string, error) {
			var err error
			running, err = schedulerRunning(tx)
			if err != nil || !running {
				return "no-op", err
			}
			if err := f.schedulerHandle(tx); err != nil {
				return "", err
			}
			live = f.schedulerLive(tx)
			return "applied", nil
		}); err != nil {
			return err
		}
		if !running {
			return nil
		}
	}
	wait, err := f.Config.scheduleWait()
	if err != nil {
		return err
	}
	now, err := f.Store.Clock.Now()
	if err != nil {
		return err
	}
	cutoff := now.Add(-wait).UTC().Format(time.RFC3339)
	itemID := ""

	for _, a := range f.Config.Agents {
		a, err := appliedConfig(f.Store.DB, a)
		if err != nil {
			return err
		}
		if a.Role != "worker" {
			continue
		}
		var id string
		err = f.Store.DB.QueryRowContext(ctx, "SELECT t.id FROM ticket AS t JOIN agent ON agent.name=? WHERE "+availableSQL+" AND t.status='open' AND NOT EXISTS(SELECT 1 FROM json_each(t.deps) AS d LEFT JOIN ticket AS dep ON dep.id=d.value WHERE COALESCE(dep.status,'')<>'merged') AND (? OR EXISTS(SELECT 1 FROM kv WHERE key='sched_waiting_since:'||t.id AND value<=?)) ORDER BY t.rowid LIMIT 1", a.Name, true, true, !agentMode || !live, cutoff).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		base, err := f.PrepareAssign(ctx, id)
		base.Err = err
		req := store.Request{Actor: "pass", Command: "assign", Ticket: id}
		nextItemID := itemID
		result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
			reason := ""
			currentMode, err := scheduleMode(tx)
			if err != nil {
				return "", err
			}
			if currentMode == "agent" {
				running, err := schedulerRunning(tx)
				if err != nil || !running {
					return "no-op", err
				}
				reason, err = f.assignmentReason(tx, id)
				if err != nil || reason == "" {
					return "no-op", err
				}
			}
			t, err := ReadTicket(tx, id)
			if err != nil {
				return "", err
			}
			if ok, _ := Allowed(Actor{"pass", "pass"}, "assign", PermissionArgs{TicketStatus: t.Status}); !ok {
				return "", store.Rejected{Reason: "ticket is not open"}
			}
			applied, err := f.Assign(tx, id, a.Name, base)
			if err != nil {
				return "", err
			}
			if applied == "applied" && reason != "" {
				nextItemID, err = fallbackItem(tx, itemID, fmt.Sprintf("assigned %s to %s: %s", id, a.Name, reason))
			}
			return applied, err
		})
		if err != nil {
			if err := f.passFailure(ctx, "assign "+id, err); err != nil {
				return err
			}
			continue
		}
		if result.Code == 0 {
			itemID = nextItemID
		}
		f.AfterCommit(ctx, req, result.Effects)
	}
	if agentMode {
		return f.passPoolAssign(ctx, live, cutoff, itemID)
	}
	return nil
}

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func (c Config) scheduler() string {
	for _, a := range c.Agents {
		if a.Role == "scheduler" {
			return a.Name
		}
	}
	return ""
}

// Only the applied role can receive scheduler work during a config change.
func (f Factory) appliedScheduler(q SpecReader) (string, error) {
	name := f.Config.scheduler()
	if name == "" {
		return "", nil
	}
	config, _ := f.Config.Agent(name)
	applied, err := appliedConfig(q, config)
	if err != nil || applied.Role != "scheduler" {
		return "", err
	}
	return name, nil
}
func (c Config) scheduleWait() (time.Duration, error) {
	value := c.ScheduleWait
	if value == "" {
		value = "10m"
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < time.Minute {
		return 0, fmt.Errorf("schedule_wait must be at least 1m: %s", value)
	}
	return d, nil
}
func (c Config) maxClaims() int {
	if c.MaxClaims == 0 {
		return 3
	}
	return c.MaxClaims
}

func (c Config) addedTicketCap() int {
	if c.AddedTicketCap == nil {
		return 3
	}
	return *c.AddedTicketCap
}

func scheduleMode(q SpecReader) (string, error) {
	var mode string
	err := q.QueryRow("SELECT COALESCE((SELECT value FROM kv WHERE key='schedule_mode'),'pass')").Scan(&mode)
	return mode, err
}

// Allowed resolves coordinating permission classes against the current config
// and accepted mode, including calls made directly to core commands.
func (f Factory) Allowed(q SpecReader, actor Actor, command string, args PermissionArgs) (bool, bool, error) {
	if actor.Role == "scheduler" {
		mode, err := scheduleMode(q)
		if err != nil {
			return false, false, err
		}
		args.SchedulerActive = mode == "agent" && actor.Name == f.Config.scheduler()
	}
	if actor.Role == "concierge" {
		args.ConciergeActive = actor.Name == f.Config.concierge()
	}
	ok, violation := Allowed(actor, command, args)
	return ok, violation, nil
}
func (f Factory) Permission(q SpecReader, actor Actor, command string, args PermissionArgs) error {
	ok, _, err := f.Allowed(q, actor, command, args)
	if err != nil {
		return err
	}
	if !ok {
		return store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	return nil
}

// A store without an applied lifecycle command is up for pass purposes.
func lifecycleUp(q SpecReader) (bool, error) {
	var down bool
	err := q.QueryRow("SELECT COALESCE((SELECT command='down' FROM log WHERE kind='request' AND command IN ('up','down') AND result='applied' ORDER BY id DESC LIMIT 1),0)").Scan(&down)
	return !down, err
}
func schedulerRunning(q SpecReader) (bool, error) {
	mode, err := scheduleMode(q)
	if err != nil || mode != "agent" {
		return false, err
	}
	return lifecycleUp(q)
}
func (f Factory) applyScheduleMode(tx *store.Tx) error {
	mode := "pass"
	if name := f.Config.scheduler(); name != "" {
		config, _ := f.Config.Agent(name)
		applied, err := appliedConfig(tx, config)
		if err != nil {
			return err
		}
		if applied.Role != "scheduler" {
			return store.Rejected{Reason: fmt.Sprintf("%s role change %s to scheduler is pending", name, applied.Role)}
		}
		mode = "agent"
	}
	previous, err := scheduleMode(tx)
	if err != nil {
		return err
	}
	up, err := lifecycleUp(tx)
	if err != nil {
		return err
	}
	if previous != mode || !up {
		if _, err := tx.Exec("DELETE FROM kv WHERE substr(key,1,6)='sched_'"); err != nil {
			return err
		}
	}
	if previous != mode && mode == "pass" {
		if _, err := tx.Exec("DELETE FROM kv WHERE substr(key,1,6)='churn:' AND value IN (SELECT id FROM item WHERE kind='scheduler' AND state='open')"); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE item SET state='closed',answer='mode switched to pass',answered_at=?,answered_by=? WHERE kind='scheduler' AND state='open'", tx.At(), tx.Actor()); err != nil {
			return err
		}
	}
	return setKV(tx, "schedule_mode", mode)
}

func claimsWithoutDone(q SpecReader, id string) (int, error) {
	var n int
	err := q.QueryRow("SELECT CASE WHEN EXISTS(SELECT 1 FROM log WHERE ticket=? AND command='req done' AND kind='request' AND result='applied') THEN 0 ELSE (SELECT count(*) FROM assignment WHERE ticket=?) END", id, id).Scan(&n)
	return n, err
}
func (f Factory) AssignAs(tx *store.Tx, actor Actor, id, target string, base AssignmentBase, reassign bool) (string, error) {
	if err := f.Permission(tx, actor, "assign", PermissionArgs{}); err != nil {
		return "", err
	}
	mode, err := scheduleMode(tx)
	if err != nil {
		return "", err
	}
	if mode != "agent" || actor.Role == "human" {
		return f.Assign(tx, id, target, base)
	}
	t, err := ReadTicket(tx, id)
	if err != nil {
		return "", err
	}
	if actor.Role == "scheduler" {
		if t.Status != "open" && !reassign {
			return "", store.Rejected{Reason: id + " is assigned; use --reassign"}
		}
		n, err := claimsWithoutDone(tx, id)
		if err != nil {
			return "", err
		}
		if reassign && n >= f.Config.maxClaims() {
			return "", store.Rejected{Reason: fmt.Sprintf("%s has had %d claims without a done; the human decides", id, n)}
		}
	}
	if actor.Role == "dispatcher" && t.Status != "open" {
		var rung bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM kv WHERE key=?)", "sched_dispatch_rung:"+id).Scan(&rung); err != nil {
			return "", err
		}
		if !rung {
			return "", store.Rejected{Reason: "the scheduler owns this reassignment until the pass rings you"}
		}
	}
	return f.Assign(tx, id, target, base)
}

func (f Factory) schedulerHandle(tx *store.Tx) error {
	var missing bool
	err := tx.QueryRow("SELECT handle IS NULL FROM agent WHERE name=?", f.Config.scheduler()).Scan(&missing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if missing {
		_, err = tx.Exec("INSERT OR IGNORE INTO kv(key,value) VALUES('sched_nohandle_at',?)", tx.At())
	} else {
		_, err = tx.Exec("DELETE FROM kv WHERE key='sched_nohandle_at'")
	}
	return err
}
func (f Factory) schedulerLive(tx *store.Tx) bool {
	name, err := f.appliedScheduler(tx)
	if err != nil || name == "" {
		return false
	}
	var desired string
	var dead bool
	err = tx.QueryRow("SELECT desired,EXISTS(SELECT 1 FROM log WHERE actor=agent.name AND kind='dead' AND at>=COALESCE(agent.spawned_at,'')) FROM agent WHERE name=?", name).Scan(&desired, &dead)
	if err != nil || desired == "stopped" || dead {
		return false
	}
	var since string
	err = tx.QueryRow("SELECT value FROM kv WHERE key='sched_nohandle_at'").Scan(&since)
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	interval, e := f.Config.interval()
	return err == nil && e == nil && parsed(tx.At()).Sub(parsed(since)) <= 2*interval
}

const readyTicketSQL = `t.status='open' AND NOT EXISTS(SELECT 1 FROM json_each(t.deps) d LEFT JOIN ticket dep ON dep.id=d.value WHERE COALESCE(dep.status,'')<>'merged')`

func (f Factory) availableWorkers(q SpecReader) ([]string, error) {
	var names []string
	for _, config := range f.Config.Agents {
		a, err := appliedConfig(q, config)
		if err != nil {
			return nil, err
		}
		if a.Role != "worker" {
			continue
		}
		ok, err := available(q, a.Name, true)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if ok {
			names = append(names, a.Name)
		}
	}
	return names, nil
}
func (f Factory) assignmentReason(tx *store.Tx, id string) (string, error) {
	if !f.schedulerLive(tx) {
		return "scheduler not live", nil
	}
	var since string
	err := tx.QueryRow("SELECT value FROM kv WHERE key=?", "sched_waiting_since:"+id).Scan(&since)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	wait, err := f.Config.scheduleWait()
	if err != nil {
		return "", err
	}
	if parsed(tx.At()).Sub(parsed(since)) < wait {
		return "", nil
	}
	return "waited " + durationText(parsed(tx.At()).Sub(parsed(since))), nil
}
func durationText(d time.Duration) string {
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int64(d/time.Minute))
	}
	return d.Truncate(time.Second).String()
}

func fallbackItem(tx *store.Tx, id, body string) (string, error) {
	if id == "" {
		return addItem(tx, "scheduler", "", body, false)
	}
	result, err := tx.Exec("UPDATE item SET body=body||char(10)||? WHERE id=? AND state='open'", body, id)
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return addItem(tx, "scheduler", "", body, false)
	}
	return id, nil
}

// Bind the timeout to an assignment so an owner change cannot inherit it.
type ownerClock struct {
	Owner string
	Claim int
	Since string
}

func ownerUnavailable(q SpecReader, t Ticket) (bool, bool, error) {
	if t.Owner == "" || t.Status == "open" || t.Status == "merged" || t.Status == "cancelled" {
		return false, true, nil
	}
	var stopped, dead, recovered bool
	err := q.QueryRow("SELECT desired='stopped',EXISTS(SELECT 1 FROM log WHERE actor=agent.name AND kind='dead' AND at>=COALESCE(spawned_at,'')),desired='running' AND handle IS NOT NULL FROM agent WHERE name=?", t.Owner).Scan(&stopped, &dead, &recovered)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return stopped || dead, recovered && !dead, err
}
func readOwnerClock(q SpecReader, id string) (ownerClock, bool, error) {
	var raw string
	err := q.QueryRow("SELECT value FROM kv WHERE key=?", "sched_owner_since:"+id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ownerClock{}, false, nil
	}
	if err != nil {
		return ownerClock{}, false, err
	}
	var c ownerClock
	err = json.Unmarshal([]byte(raw), &c)
	return c, true, err
}

func (f Factory) passScheduler(ctx context.Context) error {
	running, err := schedulerRunning(f.Store.DB)
	if err != nil || !running {
		return err
	}
	var due []string
	err = f.passStep(ctx, "scheduler", func(tx *store.Tx) (string, error) {
		running, err := schedulerRunning(tx)
		if err != nil || !running {
			return "no-op", err
		}
		if err := f.schedulerHandle(tx); err != nil {
			return "", err
		}
		wait, err := f.Config.scheduleWait()
		if err != nil {
			return "", err
		}
		workers, err := f.availableWorkers(tx)
		if err != nil {
			return "", err
		}
		pool, err := f.startablePoolWorkers(tx, "")
		if err != nil {
			return "", err
		}
		rows, err := tx.Query("SELECT t.id," + readyTicketSQL + " FROM ticket t ORDER BY t.rowid")
		type state struct {
			id    string
			ready bool
		}
		var tickets []state
		if err := eachRow(rows, err, func() error {
			var s state
			if err := rows.Scan(&s.id, &s.ready); err != nil {
				return err
			}
			tickets = append(tickets, s)
			return nil
		}); err != nil {
			return "", err
		}
		var started []string
		for _, s := range tickets {
			key := "sched_waiting_since:" + s.id
			if !s.ready || len(workers) == 0 && len(pool) == 0 {
				if _, err := tx.Exec("DELETE FROM kv WHERE key IN (?,?)", key, "sched_rung:"+s.id); err != nil {
					return "", err
				}
			} else {
				var since string
				err := tx.QueryRow("SELECT value FROM kv WHERE key=?", key).Scan(&since)
				if errors.Is(err, sql.ErrNoRows) {
					if err := setKV(tx, key, tx.At()); err != nil {
						return "", err
					}
					since = tx.At()
					started = append(started, s.id)
				} else if err != nil {
					return "", err
				}
				if parsed(tx.At()).Sub(parsed(since)) >= wait/2 {
					result, err := tx.Exec("INSERT OR IGNORE INTO kv(key,value) VALUES(?,?)", "sched_rung:"+s.id, tx.At())
					if err != nil {
						return "", err
					}
					if n, _ := result.RowsAffected(); n > 0 {
						text := ""
						if len(workers) > 0 {
							text = fmt.Sprintf("%s has waited %s with %s idle; it will be assigned at %s", s.id, durationText(parsed(tx.At()).Sub(parsed(since))), workers[0], durationText(wait))
						} else {
							text = fmt.Sprintf("%s has waited %s; %s can be started from the pool; it will be assigned at %s", s.id, durationText(parsed(tx.At()).Sub(parsed(since))), pool[0], durationText(wait))
						}
						if err := f.ringScheduler(tx, text, s.id); err != nil {
							return "", err
						}
					}
				}
			}
			t, err := ReadTicket(tx, s.id)
			if err != nil {
				return "", err
			}
			unavailable, recovered, err := ownerUnavailable(tx, t)
			if err != nil {
				return "", err
			}
			c, exists, err := readOwnerClock(tx, s.id)
			if err != nil {
				return "", err
			}
			if recovered || exists && (c.Owner != t.Owner || c.Claim != t.Claim) {
				if _, err := tx.Exec("DELETE FROM kv WHERE key IN (?,?,?)", "sched_owner_since:"+s.id, "sched_dispatch_rung:"+s.id, "sched_human_rung:"+s.id); err != nil {
					return "", err
				}
				exists = false
			}
			if unavailable {
				if !exists {
					c = ownerClock{t.Owner, t.Claim, tx.At()}
					raw, err := json.Marshal(c)
					if err != nil {
						return "", err
					}
					if err := setKV(tx, "sched_owner_since:"+s.id, string(raw)); err != nil {
						return "", err
					}
					if err := f.ringScheduler(tx, fmt.Sprintf("%s's owner %s is dead; reassign it", s.id, t.Owner), s.id); err != nil {
						return "", err
					}
				}
				if parsed(tx.At()).Sub(parsed(c.Since)) >= wait {
					due = append(due, s.id)
				}
			}
			if t.Status == "merged" || t.Status == "cancelled" {
				continue
			}
			n, err := claimsWithoutDone(tx, s.id)
			if err != nil {
				return "", err
			}
			if n >= f.Config.maxClaims() {
				key := fmt.Sprintf("churn:%s:%d", s.id, n)
				var exists bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM kv WHERE key=?)", key).Scan(&exists); err != nil {
					return "", err
				}
				if !exists {
					id, err := addItem(tx, "scheduler", s.id, fmt.Sprintf("%s has had %d claims without a done; the human decides: jax assign %s <worker>", s.id, n, s.id), false)
					if err != nil {
						return "", err
					}
					if err := setKV(tx, key, id); err != nil {
						return "", err
					}
				}
			}
		}
		if len(started) > 0 {
			if err := f.ringScheduler(tx, "waiting: "+strings.Join(started, ", ")+"; run jax whoami", ""); err != nil {
				return "", err
			}
		}
		return "applied", nil
	})
	if err != nil {
		return err
	}
	return f.recoverOwners(ctx, due)
}
func (f Factory) ringScheduler(tx *store.Tx, text, ticket string) error {
	name, err := f.appliedScheduler(tx)
	if err != nil {
		return err
	}
	if name != "" {
		return tx.Outbox(name, text, "", ticket)
	}
	return nil
}

func (f Factory) recoveryWorkers(q SpecReader, owner string) ([]string, error) {
	workers, err := f.availableWorkers(q)
	if err != nil {
		return nil, err
	}
	eligible := workers[:0]
	for _, name := range workers {
		if name != owner {
			eligible = append(eligible, name)
		}
	}
	return eligible, nil
}

// Return a queued doorbell id so bookkeeping callers can deliver it after commit.
func (f Factory) ownerNeedsHelp(tx *store.Tx, t Ticket) (int64, error) {
	unavailable, _, err := ownerUnavailable(tx, t)
	if err != nil || !unavailable {
		return 0, err
	}
	c, exists, err := readOwnerClock(tx, t.ID)
	if err != nil {
		return 0, err
	}
	wait, err := f.Config.scheduleWait()
	if err != nil {
		return 0, err
	}
	if !exists || c.Owner != t.Owner || c.Claim != t.Claim || parsed(tx.At()).Sub(parsed(c.Since)) < wait {
		return 0, nil
	}
	dispatcher, err := f.dispatcher(tx)
	if err != nil {
		return 0, err
	}
	key := "sched_human_rung:" + t.ID
	if dispatcher != "" {
		key = "sched_dispatch_rung:" + t.ID
	}
	rung, err := tx.Exec("INSERT OR IGNORE INTO kv(key,value) VALUES(?,?)", key, tx.At())
	if err != nil {
		return 0, err
	}
	n, err := rung.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	text := fmt.Sprintf("%s's owner %s is dead and no worker is free; reassign it", t.ID, t.Owner)
	if dispatcher != "" {
		if err := tx.Outbox(dispatcher, text, "", t.ID); err != nil {
			return 0, err
		}
		var outboxID int64
		err := tx.QueryRow("SELECT last_insert_rowid()").Scan(&outboxID)
		return outboxID, err
	}
	_, err = addItem(tx, "scheduler", t.ID, text+": jax assign "+t.ID+" <worker>", false)
	return 0, err
}

func (f Factory) recoverOwners(ctx context.Context, due []string) error {
	for _, id := range due {
		target := ""
		var notification int64
		if err := f.Store.Bookkeep(ctx, store.Request{Actor: "pass", Command: "pass scheduler"}, func(tx *store.Tx) error {
			running, err := schedulerRunning(tx)
			if err != nil || !running {
				return err
			}
			t, err := ReadTicket(tx, id)
			if err != nil {
				return err
			}
			workers, err := f.recoveryWorkers(tx, t.Owner)
			if err != nil {
				return err
			}
			if len(workers) == 0 {
				workers, err = f.startablePoolWorkers(tx, t.Owner)
				if err != nil {
					return err
				}
				if len(workers) == 0 {
					notification, err = f.ownerNeedsHelp(tx, t)
					return err
				}
			}
			target = workers[0]
			return nil
		}); err != nil {
			return err
		}
		if notification != 0 {
			f.AfterCommit(ctx, store.Request{Actor: "pass", Command: "pass scheduler"}, []store.Effect{{Kind: "outbox", OutboxID: notification}})
		}
		if target == "" {
			continue
		}
		base, prepErr := f.PrepareAssign(ctx, id)
		base.Err = prepErr
		req := store.Request{Actor: "pass", Command: "assign", Ticket: id}
		result, err := f.Store.Write(ctx, req, func(tx *store.Tx) (string, error) {
			running, err := schedulerRunning(tx)
			if err != nil || !running {
				return "no-op", err
			}
			t, err := ReadTicket(tx, id)
			if err != nil {
				return "", err
			}
			unavailable, _, err := ownerUnavailable(tx, t)
			if err != nil {
				return "", err
			}
			c, exists, err := readOwnerClock(tx, id)
			if err != nil {
				return "", err
			}
			wait, err := f.Config.scheduleWait()
			if err != nil {
				return "", err
			}
			if !unavailable || !exists || c.Owner != t.Owner || c.Claim != t.Claim || parsed(tx.At()).Sub(parsed(c.Since)) < wait {
				return "no-op", nil
			}
			workers, err := f.recoveryWorkers(tx, t.Owner)
			if err != nil {
				return "", err
			}
			started := false
			if len(workers) == 0 {
				workers, err = f.startablePoolWorkers(tx, t.Owner)
				if err != nil {
					return "", err
				}
				if len(workers) == 0 {
					_, err := f.ownerNeedsHelp(tx, t)
					return "no-op", err
				}
				started = true
			}
			if ok, _ := Allowed(Actor{"pass", "pass"}, "assign", PermissionArgs{TicketStatus: t.Status, DeadOwnerDue: true}); !ok {
				return "", store.Rejected{Reason: "dead owner recovery is not allowed"}
			}
			if started {
				if err := startPoolWorker(tx, workers[0]); err != nil {
					return "", err
				}
			}
			applied, err := f.Assign(tx, id, workers[0], base)
			if err != nil {
				return "", err
			}
			if applied == "applied" {
				annotation := ""
				if started {
					annotation = " (started from the pool)"
				}
				_, err = addItem(tx, "scheduler", id, fmt.Sprintf("assigned %s to %s%s: owner %s dead or stopped for %s", id, workers[0], annotation, t.Owner, durationText(wait)), false)
			}
			return applied, err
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

func (f Factory) scheduleBriefing(actor Actor, out io.Writer) error {
	mode, err := scheduleMode(f.Store.DB)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "schedule:", mode)
	if mode == "agent" {
		fmt.Fprintln(out, "scheduler:", f.Config.scheduler())
	}
	if name := f.Config.concierge(); name != "" {
		fmt.Fprintln(out, "concierge:", name)
	}
	if actor.Role != "scheduler" {
		return nil
	}
	workers, err := f.availableWorkers(f.Store.DB)
	if err != nil {
		return err
	}
	pool, err := f.startablePoolWorkers(f.Store.DB, "")
	if err != nil {
		return err
	}
	now, err := f.Store.Clock.Now()
	if err != nil {
		return err
	}
	rows, err := f.Store.DB.Query("SELECT t.id,COALESCE(k.value,'') FROM ticket t LEFT JOIN kv k ON k.key='sched_waiting_since:'||t.id WHERE " + readyTicketSQL + " ORDER BY t.rowid")
	var waiting, ready []string
	if err := eachRow(rows, err, func() error {
		var id, since string
		if err := rows.Scan(&id, &since); err != nil {
			return err
		}
		if len(workers) > 0 || len(pool) > 0 {
			if since == "" {
				since = now.UTC().Format(time.RFC3339)
			}
			waiting = append(waiting, fmt.Sprintf("waiting: %s waited %s", id, durationText(now.Sub(parsed(since)))))
		} else {
			ready = append(ready, "ready, no worker: "+id)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, line := range append(waiting, ready...) {
		fmt.Fprintln(out, line)
	}
	for _, name := range workers {
		pool, err := f.poolWorker(f.Store.DB, name)
		if err != nil {
			return err
		}
		suffix := ""
		if pool {
			suffix = " (pool)"
		}
		fmt.Fprintln(out, "available:", name+suffix)
	}
	allPool, err := f.poolWorkers(f.Store.DB)
	if err != nil {
		return err
	}
	for _, name := range allPool {
		a, err := readAgent(f.Store.DB, name)
		if err != nil {
			return err
		}
		if a.Desired != "stopped" {
			continue
		}
		by, err := stoppedBy(f.Store.DB, name)
		if err != nil {
			return err
		}
		if by == "" {
			by = "nobody recorded"
		}
		fmt.Fprintf(out, "stopped pool worker: %s (by %s)\n", name, by)
	}
	count, err := addedTicketCount(f.Store.DB, actor.Name)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "added: %d of %d this epoch\n", count, f.Config.addedTicketCap())
	rows, err = f.Store.DB.Query("SELECT id,body FROM item WHERE kind='scheduler' AND state='open' ORDER BY rowid")
	return eachRow(rows, err, func() error {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return err
		}
		head := []rune(strings.ReplaceAll(body, "\n", " "))
		if len(head) > 80 {
			head = head[:80]
		}
		fmt.Fprintln(out, id, string(head))
		return nil
	})
}

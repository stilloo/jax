package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/roles"
)

func conciergeFixture(t *testing.T) Factory {
	t.Helper()
	f := schedulerFixture(t)
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "desk", Role: "concierge", CLI: []string{"scripted-agent"}})
	runBookkeep(t, f, f.EnsureAgents)
	agentsPass(t, f)
	return f
}

func tablesExceptLog(t *testing.T, f Factory) string {
	t.Helper()
	return conciergeTables(t, f.Store.DB)
}
func conciergeTables(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table' AND name!='log' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	var result strings.Builder
	for _, name := range names {
		fmt.Fprintln(&result, name)
		rows, err := db.Query(`SELECT * FROM "` + strings.ReplaceAll(name, `"`, `""`) + `" ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			ptrs := make([]any, len(columns))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&result, string(data))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return result.String()
}
func TestConciergeConfig(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	desk := "[[agent]]\nname='desk'\nrole='concierge'\n"
	for _, tc := range []struct{ name, text, want string }{
		{"one", desk, ""}, {"with scheduler", desk + "[[agent]]\nname='planner'\nrole='scheduler'\n", ""},
		{"two", desk + "[[agent]]\nname='other'\nrole='concierge'\n", "only one concierge"},
		{"human", "[[agent]]\nname='human'\nrole='concierge'\n", `concierge name "human" is reserved for the human`},
		{"pool", desk + "pool=true\n", "pool is for workers only: desk"}, {"none", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(tc.text))
			c, err := LoadConfig()
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("config %+v: %v; want %s", c, err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := "desk"
			if tc.name == "none" {
				want = ""
			}
			if c.concierge() != want {
				t.Fatalf("concierge=%q want %q", c.concierge(), want)
			}
		})
	}
}
func TestConciergePermissions(t *testing.T) {
	f := conciergeFixture(t)
	allowed := map[string]bool{"whoami": true, "list": true, "needs-you": true, "peek": true, "review show": true, "send": true, "inbox": true}
	args := PermissionArgs{Owner: "desk", Claim: 1, CurrentClaim: 1, Pool: true, DeadOwnerDue: true, Clarification: true, ItemKind: "question", Source: "docs"}
	commands := []string{"whoami", "list", "needs-you", "spec propose", "req start", "req done", "req needs-user", "req reread", "req blocked"}
	for command := range permissions {
		commands = append(commands, command)
	}
	for _, mode := range []string{"agent", "pass"} {
		t.Run(mode, func(t *testing.T) {
			runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "schedule_mode", mode) })
			for _, command := range commands {
				ok, violation, err := f.Allowed(f.Store.DB, Actor{"desk", "concierge"}, command, args)
				if err != nil || ok != allowed[command] || violation {
					t.Fatalf("%s: %t %t %v", command, ok, violation, err)
				}
			}
			for command := range allowed {
				if ok, _, err := f.Allowed(f.Store.DB, Actor{"old-desk", "concierge"}, command, args); err != nil || ok {
					t.Fatalf("stale %s: %t %v", command, ok, err)
				}
				if ok, _ := Allowed(Actor{"desk", "concierge"}, command, args); ok {
					t.Fatalf("inactive %s allowed", command)
				}
			}
		})
	}
	f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
	ticketWrite(t, f, "desk", "send", func(tx *store.Tx) (string, error) {
		return f.Send(tx, Actor{"desk", "concierge"}, "worker-1", "hi", SendArgs{})
	}, 3)
}
func TestConciergeCannotChangeState(t *testing.T) {
	f := conciergeFixture(t)
	assignTicket(t, f, "T-1", "worker-1")
	var question, decision string
	runBookkeep(t, f, func(tx *store.Tx) error {
		var err error
		question, err = addItem(tx, "question", "T-1", "question", false)
		if err != nil {
			return err
		}
		decision, err = addItem(tx, "decision", "T-1", "decision", false)
		return err
	})
	actor := Actor{"desk", "concierge"}
	before := tablesExceptLog(t, f)
	boundary := specValue(t, f.Store.DB, "SELECT MAX(id) FROM log")
	for name, fn := range map[string]func(*store.Tx) (string, error){
		"answer question": func(tx *store.Tx) (string, error) { return f.Answer(tx, actor, question, "yes", "", "", "") },
		"answer decision": func(tx *store.Tx) (string, error) { return f.Answer(tx, actor, decision, "yes", "", "", "") },
		"ack":             func(tx *store.Tx) (string, error) { return f.Ack(tx, actor, "all") },
		"decide":          func(tx *store.Tx) (string, error) { return f.Decide(tx, actor, "T-1", "choice") },
		"assign": func(tx *store.Tx) (string, error) {
			return f.AssignAs(tx, actor, "T-1", "worker-2", AssignmentBase{}, true)
		},
		"ticket add": func(tx *store.Tx) (string, error) {
			return f.AddTicketsAs(tx, actor, []byte("[[ticket]]\nid='T-3'\ntitle='Support'\nowns=[]\n"), "")
		},
		"req done": func(tx *store.Tx) (string, error) {
			return f.Request(tx, actor, "done", "T-1", RequestArgs{Claim: 1, Ref: "17", SHA: "head"})
		},
		"req blocked": func(tx *store.Tx) (string, error) {
			return f.Request(tx, actor, "blocked", "T-1", RequestArgs{Claim: 1, Question: "blocked"})
		},
		"review early": func(tx *store.Tx) (string, error) { return f.EarlyReview(tx, actor, "T-1", "", EarlyReviewBase{}) },
	} {
		r := ticketWrite(t, f, "desk", name, fn, 3)
		if r.Result != "rejected:not allowed for desk" {
			t.Fatal(name, r)
		}
	}
	for _, command := range []string{"up", "down", "stop", "start"} {
		r := ticketWrite(t, f, "desk", command, func(tx *store.Tx) (string, error) { return f.Control(tx, actor, command, "worker-1") }, 3)
		if r.Result != "rejected:not allowed for desk" {
			t.Fatal(r)
		}
	}
	if _, err := f.Ready(context.Background(), actor, "T-1", io.Discard, io.Discard); store.ExitCode(err) != 3 || err.Error() != "rejected:not allowed for desk" {
		t.Fatal(err)
	}
	if err := f.Auth(context.Background(), actor, "claude", strings.NewReader(""), io.Discard, io.Discard); store.ExitCode(err) != 3 || err.Error() != "rejected:not allowed for desk" {
		t.Fatal(err)
	}
	if after := tablesExceptLog(t, f); after != before {
		t.Fatalf("state changed\nbefore %s\nafter %s", before, after)
	}
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE id>? AND (kind!='request' OR result!='rejected:not allowed for desk' OR actor!='desk')", boundary)
	// A completed ticket would reach the forge if authorization ran too late.
	reviewExec(t, f, "UPDATE ticket SET status='done',done_ref='17',done_head_sha='head' WHERE id='T-1'")
	probes := t.TempDir()
	calls := filepath.Join(probes, "calls")
	writeFile(t, filepath.Join(probes, "jax-forge-probe"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+calls+"\"\nprintf '{}'\n"))
	if err := os.Chmod(filepath.Join(probes, "jax-forge-probe"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", probes+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.Config.Forge = "probe"
	before = tablesExceptLog(t, f)
	if _, err := f.Ready(context.Background(), actor, "T-1", io.Discard, io.Discard); store.ExitCode(err) != 3 {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("forge called: %v", err)
	}
	if tablesExceptLog(t, f) != before {
		t.Fatal("ready changed state")
	}
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='gate'")
}
func TestConciergeRelay(t *testing.T) {
	for _, mode := range []string{"agent", "pass"} {
		t.Run(mode, func(t *testing.T) {
			f := conciergeFixture(t)
			runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "schedule_mode", mode) })
			actor := Actor{"desk", "concierge"}
			send := func(sender Actor, target, text string, args SendArgs, code int) store.Result {
				return ticketWrite(t, f, sender.Name, "send", func(tx *store.Tx) (string, error) { return f.Send(tx, sender, target, text, args) }, code)
			}
			r := send(actor, "worker-1", "From the human, through the concierge: pause T-1", SendArgs{Expect: "30m", Ticket: "T-1"}, 0)
			if r.Result != "M-1" {
				t.Fatal(r)
			}
			wantState(t, f, "desk:worker-1:T-1", "SELECT sender||':'||recipient||':'||ticket FROM message WHERE id='M-1'")
			wantState(t, f, "M-1 from desk; run jax inbox", "SELECT text FROM outbox WHERE agent='worker-1' AND text LIKE 'M-1 %'")
			send(Actor{"worker-1", "worker"}, "desk", "paused", SendArgs{ReplyTo: "M-1"}, 0)
			wantState(t, f, "M-2 from worker-1; run jax inbox", "SELECT text FROM outbox WHERE agent='desk' AND text LIKE 'M-2 %'")
			ticketWrite(t, f, "desk", "inbox", func(tx *store.Tx) (string, error) {
				text, err := f.Inbox(tx, actor)
				if !strings.Contains(text, "M-2") || !strings.Contains(text, "paused") {
					t.Fatal(text)
				}
				return "applied", err
			}, 0)
			wantState(t, f, "1", "SELECT count(*) FROM message WHERE id='M-2' AND read_at IS NOT NULL")
			wantState(t, f, "1", "SELECT count(*) FROM message WHERE id='M-1' AND expect_by IS NULL")
			if r := send(actor, "human", "hi", SendArgs{}, 3); !strings.Contains(r.Result, "use req needs-user") {
				t.Fatal(r)
			}
			send(actor, "worker-1", "urgent relay", SendArgs{Urgent: true}, 0)
			wantState(t, f, "1", "SELECT urgent FROM message WHERE id='M-3'")
			wantState(t, f, "urgent M-3 from desk; run jax inbox", "SELECT text FROM outbox WHERE agent='worker-1' AND text LIKE 'urgent M-3 %'")
		})
	}
}
func TestConciergeNeedsYouLeavesDigest(t *testing.T) {
	f := conciergeFixture(t)
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := addItem(tx, "question", "T-1", "Need input", false); return err })
	var desk, human bytes.Buffer
	if err := f.Read(context.Background(), Actor{"desk", "concierge"}, "needs-you", "", false, &desk); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key IN ('last_digest','last_digest_log_id')")
	if err := f.Read(context.Background(), Actor{"human", "human"}, "needs-you", "", false, &human); err != nil {
		t.Fatal(err)
	}
	if desk.String() != human.String() || !strings.Contains(desk.String(), "Need input") {
		t.Fatalf("desk %s human %s", &desk, &human)
	}
	wantState(t, f, "2", "SELECT count(*) FROM kv WHERE key IN ('last_digest','last_digest_log_id')")
}
func TestWhoamiConcierge(t *testing.T) {
	f := conciergeFixture(t)
	for _, mode := range []string{"agent", "pass"} {
		runBookkeep(t, f, func(tx *store.Tx) error { return setKV(tx, "schedule_mode", mode) })
		for _, role := range []string{"worker", "dispatcher", "architect", "reviewer", "scheduler", "concierge"} {
			actor := Actor{"reader", role}
			if role == "scheduler" {
				actor.Name = "planner"
			}
			if role == "concierge" {
				actor.Name = "desk"
			}
			var out bytes.Buffer
			// In pass mode a scheduler is inactive; test the shared briefing directly.
			if role == "scheduler" && mode == "pass" {
				if err := f.scheduleBriefing(actor, &out); err != nil {
					t.Fatal(err)
				}
			} else if err := f.Read(context.Background(), actor, "whoami", "", false, &out); err != nil {
				t.Fatal(role, err)
			}
			want := "schedule: pass\nconcierge: desk\n"
			if mode == "agent" {
				want = "schedule: agent\nscheduler: planner\nconcierge: desk\n"
			}
			if !strings.Contains(out.String(), want) || mode == "pass" && strings.Contains(out.String(), "scheduler:") {
				t.Fatal(role, out.String())
			}
		}
	}
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"human", "human"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "concierge:") {
		t.Fatal(out.String())
	}
	f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
	for _, role := range []string{"worker", "dispatcher", "architect", "reviewer", "scheduler", "concierge"} {
		out.Reset()
		if err := f.scheduleBriefing(Actor{"reader", role}, &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "concierge:") {
			t.Fatal(out.String())
		}
	}
}
func TestConciergeHome(t *testing.T) {
	f := conciergeFixture(t)
	home := filepath.Join(f.Store.Home, "homes", f.Store.Key, "desk")
	if specValue(t, f.Store.DB, "SELECT COALESCE(handle,'') FROM agent WHERE name='desk'") == "" {
		t.Fatal("no handle")
	}
	log, err := os.ReadFile(filepath.Join(os.Getenv("JAX_FAKE_DIR"), "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(log), "\n") {
		var entry struct {
			Op   string `json:"op"`
			Name string `json:"name"`
			Cwd  string `json:"cwd"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.Op == "spawn" && strings.Contains(entry.Name, "-desk-") {
			if entry.Cwd != filepath.Join(home, "repo") {
				t.Fatal(entry)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no concierge spawn: %s", log)
	}
	if _, err := os.Stat(filepath.Join(home, "repo", ".git")); err != nil {
		t.Fatal(err)
	}
	text, _ := roles.Files.ReadFile("concierge.md")
	copy, err := os.ReadFile(filepath.Join(filepath.Dir(f.Store.Path), "roles", "concierge.md"))
	if err != nil || !bytes.Equal(text, copy) {
		t.Fatal("role text", err)
	}
	wantState(t, f, "You are desk in jax. Read "+filepath.Join(filepath.Dir(f.Store.Path), "roles", "concierge.md")+", then run jax whoami", "SELECT text FROM outbox WHERE agent='desk' ORDER BY id LIMIT 1")
	paths, err := filepath.Glob(filepath.Join(f.Store.Home, "worktrees", f.Store.Key, "*desk*"))
	if err != nil || len(paths) != 0 {
		t.Fatal(paths, err)
	}
	actor, err := ResolveActor(context.Background(), f.Store, filepath.Join(home, "repo"), "", f.Config)
	if err != nil || actor != (Actor{"desk", "concierge"}) {
		t.Fatal(actor, err)
	}
	base, err := f.PrepareAssign(context.Background(), "T-1")
	if err != nil {
		t.Fatal(err)
	}
	r := ticketWrite(t, f, "human", "assign", func(tx *store.Tx) (string, error) { return f.Assign(tx, "T-1", "desk", base) }, 3)
	if !strings.Contains(r.Result, "agent is not a worker") {
		t.Fatal(r)
	}
}
func TestConciergeRetired(t *testing.T) {
	for _, resident := range []bool{false, true} {
		for _, via := range []string{"up", "pass"} {
			for _, change := range []string{"removed", "worker", "reviewer to concierge"} {
				t.Run(fmt.Sprintf("resident=%t/%s/%s", resident, via, change), func(t *testing.T) {
					f := conciergeFixture(t)
					if resident {
						f.Config.Reviews = "resident"
					} else {
						f.Config.Reviews = "subprocess"
					}
					original := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='desk'")
					switch change {
					case "removed":
						f.Config.Agents = f.Config.Agents[:len(f.Config.Agents)-1]
					case "worker":
						f.Config.Agents[len(f.Config.Agents)-1].Role = "worker"
					case "reviewer to concierge":
						runBookkeep(t, f, func(tx *store.Tx) error {
							return setKV(tx, "agent_config:desk", `{"name":"desk","role":"reviewer","cli":["scripted-agent"]}`)
						})
					}
					if via == "up" {
						r := control(t, f, Actor{"human", "human"}, "up", "", "")
						if r.Code != 0 {
							t.Fatal(r)
						}
					} else {
						agentsPass(t, f)
					}
					if change == "removed" {
						wantState(t, f, "stopped:", "SELECT desired||':'||COALESCE(handle,'') FROM agent WHERE name='desk'")
						log, err := os.ReadFile(filepath.Join(os.Getenv("JAX_FAKE_DIR"), "log.jsonl"))
						if err != nil {
							t.Fatal(err)
						}
						if !strings.Contains(string(log), `"op":"stop","name":"`+original+`"`) {
							t.Fatalf("not stopped: %s", log)
						}
					} else {
						wantState(t, f, "running", "SELECT desired FROM agent WHERE name='desk'")
					}
				})
			}
		}
	}
}
func TestConciergeHangRestart(t *testing.T) {
	f := conciergeFixture(t)
	original := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='desk'")
	agentLog(t, f, "desk", "hook", "prompt", "", "{}")
	reviewExec(t, f, "UPDATE agent SET last_hook='pre_tool',last_hook_at='2026-11-05T00:00:00Z' WHERE name='desk'")
	schedulerAt(t, 7200)
	agentsPass(t, f)
	wantState(t, f, original, "SELECT handle FROM agent WHERE name='desk'")
	schedulerAt(t, 7201)
	agentsPass(t, f)
	if specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='desk'") == original {
		t.Fatal("hung concierge not restarted")
	}
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='desk' AND kind='restart'")
	agentLog(t, f, "desk", "hook", "prompt", "", "{}")
	reviewExec(t, f, "UPDATE agent SET last_hook='stop',last_hook_at='2026-11-05T00:00:00Z' WHERE name='desk'")
	schedulerAt(t, 14402)
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='desk' AND kind='restart'")
}

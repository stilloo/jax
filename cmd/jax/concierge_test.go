package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func conciergeSnapshot(t *testing.T, db *sql.DB) string {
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
	var out strings.Builder
	for _, name := range names {
		fmt.Fprintln(&out, name)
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
			ptrs := make([]any, len(values))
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
			fmt.Fprintln(&out, string(data))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return out.String()
}
func TestConciergeCommandsCLI(t *testing.T) {
	f, key := liveCLIFixture(t)
	path := filepath.Join(f.home, "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, []byte("[[agent]]\nname='desk'\nrole='concierge'\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	db := f.database(t)
	storeDir := filepath.Join(f.home, "stores", key)
	// Recording probes are safe even if a broken gate lets a check through.
	shim := t.TempDir()
	calls := filepath.Join(shim, "calls")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{
		"git":               "#!/bin/sh\ncase \"$*\" in *ls-remote*) printf 'ls-remote\\n' >> \"$CONCIERGE_CALLS\";; esac\nexec \"$CONCIERGE_GIT\" \"$@\"\n",
		"jax-runtime-probe": "#!/bin/sh\nprintf 'runtime %s\\n' \"$*\" >> \"$CONCIERGE_CALLS\"\ncat >/dev/null\nprintf '{}'\n",
		"jax-forge-git":     "#!/bin/sh\nprintf 'forge %s\\n' \"$*\" >> \"$CONCIERGE_CALLS\"\ncat >/dev/null\nprintf '{}'\n",
		"jax-forge-github":  "#!/bin/sh\nprintf 'forge github %s\\n' \"$*\" >> \"$CONCIERGE_CALLS\"\ncat >/dev/null\nprintf '{}'\n",
		"gh":                "#!/bin/sh\nprintf 'gh %s\\n' \"$*\" >> \"$CONCIERGE_CALLS\"\nexit 1\n",
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(shim, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.env = append(f.env, "PATH="+shim+string(os.PathListSeparator)+filepath.Dir(f.binary)+string(os.PathListSeparator)+os.Getenv("PATH"), "CONCIERGE_CALLS="+calls, "CONCIERGE_GIT="+realGit)
	args := map[string][]string{
		"auth": {"auth", "claude"}, "peek": {"peek", "worker-1"}, "send": {"send", "worker-1", "hi"}, "inbox": {"inbox"},
		"ask": {"ask", "why"}, "taste promote": {"taste", "promote", "N-9", "T1"}, "taste strike": {"taste", "strike", "T1"},
		"req blocked": {"req", "blocked", "T-1", "--claim", "1", "blocked"}, "up": {"up"}, "down": {"down"}, "stop": {"stop", "worker-1"}, "start": {"start", "worker-1"},
		"spec freeze": {"spec", "freeze", "missing.md"}, "spec propose": {"spec", "propose", "--patch", "missing.patch", "--tickets", "T-1", "why"},
		"spec accept": {"spec", "accept", "N-9"}, "spec reject": {"spec", "reject", "N-9", "no"}, "ticket add": {"ticket", "add", "missing.toml"}, "assign": {"assign", "T-1", "worker-1"},
		"req start": {"req", "start", "T-1", "--claim", "1"}, "req done": {"req", "done", "T-1", "--claim", "1", "--sha", "head", "--ref", "17"},
		"req needs-user": {"req", "needs-user", "T-1", "--claim", "1", "why"}, "req reread": {"req", "reread", "T-1", "--claim", "1", "--version", "1"},
		"pass": {"pass"}, "needs-you": {"needs-you"}, "decide": {"decide", "T-9", "choice"}, "ack": {"ack", "all"}, "answer": {"answer", "N-9", "yes"},
		"review request": {"review", "request", "T-1", "--head", "head", "--round", "1"}, "review early": {"review", "early", "T-1"},
		"review post": {"review", "post", "RV-9", "--claim", "1", "--file", "missing.toml"}, "review show": {"review", "show", "RS-9"},
		"review cancel": {"review", "cancel", "RS-9"}, "review waive": {"review", "waive", "RS-9", "--family", "openai", "--reason", "why"},
		"review":        {"review", "T-1", "--claim", "1", "--spec-version", "1", "--head", "head", "--round", "1", "--file", "missing.toml"},
		"runtime check": {"runtime", "check", "probe"}, "forge check": {"forge", "check", "git"}, "ready": {"ready", "T-1"}, "whoami": {"whoami"}, "list": {"list"},
	}
	allowed := map[string]int{"peek": 1, "send": 0, "inbox": 0, "review show": 4, "whoami": 0, "list": 0, "needs-you": 0}
	refuse := func(t *testing.T, cli []string) {
		t.Helper()
		before := conciergeSnapshot(t, db)
		os.Remove(filepath.Join(storeDir, "pass.kick"))
		output := f.run(t, "desk", 3, cli...)
		if !strings.Contains(output, "not allowed for desk") {
			t.Fatal(output)
		}
		if conciergeSnapshot(t, db) != before {
			t.Fatal("refusal changed state")
		}
		if cliValue(t, db, "SELECT count(*) FROM log WHERE kind='gate'") != "0" {
			t.Fatal("gate logged")
		}
		if _, err := os.Stat(filepath.Join(storeDir, "pass.kick")); !os.IsNotExist(err) {
			t.Fatalf("refusal kicked pass: %v", err)
		}
	}
	for _, command := range commands {
		cli, ok := args[command.name]
		if !ok {
			t.Fatalf("missing command: %s", command.name)
		}
		if _, ok := allowed[command.name]; !ok {
			t.Run(command.name, func(t *testing.T) { refuse(t, cli) })
		}
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		data, _ := os.ReadFile(calls)
		t.Fatalf("forbidden side effects: %s %v", data, err)
	}
	t.Run("human request id", func(t *testing.T) {
		boundary := cliValue(t, db, "SELECT COALESCE(MAX(id),0) FROM log")
		f.run(t, "", 0, "--rid", "human-ack", "ack", "all")
		refuse(t, []string{"--rid", "human-ack", "ack", "all"})
		if got := cliValue(t, db, "SELECT count(*) FROM log WHERE id>? AND actor='desk' AND command='ack' AND result='rejected:not allowed for desk'", boundary); got != "1" {
			t.Fatal("replay refusal not logged", got)
		}
	})
	t.Run("lifecycle lock", func(t *testing.T) {
		lock, err := os.OpenFile(filepath.Join(storeDir, "pass.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		for _, command := range []string{"up", "down"} {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			cmd := exec.CommandContext(ctx, f.binary, command)
			cmd.Dir = f.repo
			cmd.Env = append(append([]string{}, f.env...), "JAX_AGENT=desk")
			output, err := cmd.CombinedOutput()
			cancel()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != 3 || !strings.Contains(string(output), "not allowed for desk") {
				t.Fatalf("lock refusal: %s %v", output, err)
			}
		}
	})
	t.Run("before remote preparation", func(t *testing.T) {
		f.run(t, "", 0, "assign", "T-1", "worker-1")
		if _, err := db.Exec("INSERT OR REPLACE INTO kv VALUES('review_mode','resident')"); err != nil {
			t.Fatal(err)
		}
		os.Remove(calls)
		refuse(t, args["assign"])
		refuse(t, args["review early"])
		if _, err := os.Stat(calls); !os.IsNotExist(err) {
			data, _ := os.ReadFile(calls)
			t.Fatalf("remote preparation: %s %v", data, err)
		}
		if _, err := db.Exec("UPDATE ticket SET status='done',done_ref='17',done_head_sha='head' WHERE id='T-1'"); err != nil {
			t.Fatal(err)
		}
		refuse(t, args["ready"])
		if _, err := os.Stat(calls); !os.IsNotExist(err) {
			t.Fatal("ready reached forge", err)
		}
	})
	t.Run("unresolved managed identity", func(t *testing.T) {
		home := filepath.Join(f.home, "homes", key, "desk")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		for _, failure := range []string{"unreadable store", "wrong schema", "invalid applied config", "malformed global config", "empty applied identity", "empty applied name", "empty applied role", "unknown home"} {
			t.Run(failure, func(t *testing.T) {
				cwd, actor, diagnosticCode := home, "desk", 1
				switch failure {
				case "unreadable store":
					if err := os.Rename(storeDir, storeDir+".saved"); err != nil {
						t.Fatal(err)
					}
					defer os.Rename(storeDir+".saved", storeDir)
				case "wrong schema":
					if _, err := db.Exec("UPDATE kv SET value='0' WHERE key='schema_version'"); err != nil {
						t.Fatal(err)
					}
					defer db.Exec("UPDATE kv SET value='4' WHERE key='schema_version'")
				case "invalid applied config":
					if _, err := db.Exec("INSERT OR REPLACE INTO kv VALUES('agent_config:desk','{')"); err != nil {
						t.Fatal(err)
					}
					defer db.Exec("DELETE FROM kv WHERE key='agent_config:desk'")
				case "malformed global config":
					original, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("runtime=["), 0600); err != nil {
						t.Fatal(err)
					}
					defer os.WriteFile(path, original, 0600)
				case "empty applied identity", "empty applied name", "empty applied role":
					raw := map[string]string{"empty applied identity": "{}", "empty applied name": `{"role":"concierge"}`, "empty applied role": `{"name":"desk"}`}[failure]
					if _, err := db.Exec("INSERT OR REPLACE INTO kv VALUES('agent_config:desk',?)", raw); err != nil {
						t.Fatal(err)
					}
					defer db.Exec("DELETE FROM kv WHERE key='agent_config:desk'")
					diagnosticCode = 3
					if failure == "empty applied role" {
						diagnosticCode = 0
					}
				case "unknown home":
					cwd, actor, diagnosticCode = filepath.Join(f.home, "homes", key, "outsider"), "outsider", 0
					if err := os.MkdirAll(cwd, 0700); err != nil {
						t.Fatal(err)
					}
				}
				os.Remove(calls)
				for _, name := range []string{"ready", "runtime check", "forge check"} {
					output := f.runAt(t, cwd, actor, 3, args[name]...)
					if !strings.Contains(output, "cannot resolve managed agent:") {
						t.Fatal(output)
					}
				}
				output := f.runAt(t, cwd, actor, diagnosticCode, "whoami")
				if output == "" || strings.Contains(output, "cannot resolve managed agent:") {
					t.Fatalf("whoami did not reach its normal diagnostic path: %s", output)
				}
				if _, err := os.Stat(calls); !os.IsNotExist(err) {
					t.Fatal("unresolved session invoked a backend", err)
				}
			})
		}
	})
	t.Run("managed session outside store", func(t *testing.T) {
		cwd := t.TempDir()
		for _, env := range []struct{ name, agent, key string }{{"agent", "desk", ""}, {"key", "", key}, {"both", "desk", key}} {
			t.Run(env.name, func(t *testing.T) {
				session := f
				session.env = append(append([]string{}, f.env...), "JAX_KEY="+env.key)
				for _, cli := range [][]string{args["runtime check"], args["forge check"], {"forge", "check", "github", "--repo", "fixture/jax-forge-check"}} {
					t.Run(strings.Join(cli[:3], " "), func(t *testing.T) {
						os.Remove(calls)
						output := session.runAt(t, cwd, env.agent, 3, cli...)
						if !strings.Contains(output, "cannot resolve managed agent:") {
							t.Fatal(output)
						}
						if _, err := os.Stat(calls); !os.IsNotExist(err) {
							t.Fatal("unresolved session invoked a backend", err)
						}
					})
				}
				output := session.runAt(t, cwd, env.agent, 1, "whoami")
				if output == "" || strings.Contains(output, "cannot resolve managed agent:") {
					t.Fatalf("whoami did not reach its normal diagnostic path: %s", output)
				}
			})
		}
	})
	t.Run("managed session without agent name", func(t *testing.T) {
		session := f
		session.env = append(append([]string{}, f.env...), "JAX_KEY="+key)
		for _, cli := range [][]string{args["ready"], args["ack"], args["runtime check"], args["forge check"], {"forge", "check", "github", "--repo", "fixture/jax-forge-check"}} {
			t.Run(strings.Join(cli, " "), func(t *testing.T) {
				before := conciergeSnapshot(t, db)
				os.Remove(calls)
				output := session.run(t, "", 3, cli...)
				if !strings.Contains(output, "cannot resolve managed agent:") {
					t.Fatal(output)
				}
				if conciergeSnapshot(t, db) != before {
					t.Fatal("unresolved session changed state")
				}
				if _, err := os.Stat(calls); !os.IsNotExist(err) {
					t.Fatal("unresolved session invoked a backend", err)
				}
			})
		}
		output := session.run(t, "", 0, "whoami")
		if !strings.HasPrefix(output, "human/terminal\n") || strings.Contains(output, "cannot resolve managed agent:") {
			t.Fatalf("whoami did not reach its normal diagnostic path: %s", output)
		}
	})
	t.Run("concierge identity across directories", func(t *testing.T) {
		f.run(t, "", 0, "assign", "T-2", "worker-2")
		for _, cwd := range []string{filepath.Join(f.home, "homes", key, "worker-1"), filepath.Join(f.home, "worktrees", key, "T-2-c1")} {
			t.Run(filepath.Base(cwd), func(t *testing.T) {
				for _, sessionKey := range []string{"", key} {
					t.Run("key="+sessionKey, func(t *testing.T) {
						session := f
						session.env = append(append([]string{}, f.env...), "JAX_KEY="+sessionKey)
						for _, cli := range [][]string{args["ack"], {"assign", "T-2", "worker-1"}, {"req", "done", "T-2", "--claim", "1", "--sha", "head", "--ref", "17"}} {
							before := conciergeSnapshot(t, db)
							os.Remove(calls)
							output := session.runAt(t, cwd, "desk", 3, cli...)
							if !strings.Contains(output, "not allowed for desk") {
								t.Fatal(output)
							}
							if conciergeSnapshot(t, db) != before {
								t.Fatal("refusal changed state")
							}
							if _, err := os.Stat(calls); !os.IsNotExist(err) {
								t.Fatal("refusal invoked a backend", err)
							}
						}
						output := session.runAt(t, cwd, "desk", 0, "whoami")
						if !strings.HasPrefix(output, "desk\nreviews:") {
							t.Fatalf("concierge identity changed with cwd: %s", output)
						}
						worker := session.runAt(t, cwd, "worker-1", 0, "whoami")
						wantWorker := "worker-1"
						if filepath.Base(cwd) == "T-2-c1" {
							wantWorker = "worker-2"
						}
						if !strings.HasPrefix(worker, wantWorker+"\n") {
							t.Fatalf("worker identity changed: %s", worker)
						}
					})
				}
			})
		}
	})
	for _, command := range commands {
		if code, ok := allowed[command.name]; ok {
			t.Run("allowed "+command.name, func(t *testing.T) {
				output := f.run(t, "desk", code, args[command.name]...)
				if strings.Contains(output, "not allowed for desk") {
					t.Fatal(output)
				}
				if command.name == "send" && output != "M-1" {
					t.Fatal(output)
				}
				if command.name == "whoami" && !strings.Contains(output, "concierge: desk") {
					t.Fatal(output)
				}
			})
		}
	}
	// Worker setup checks still reach their selected backends.
	os.Remove(calls)
	f.run(t, "worker-1", 1, "runtime", "check", "probe")
	f.run(t, "worker-1", 1, "forge", "check", "git")
	recorded, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(recorded), "runtime ") || !strings.Contains(string(recorded), "forge ") {
		t.Fatalf("worker probes %s: %v", recorded, err)
	}
}

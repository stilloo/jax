package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func cutFactory(t *testing.T) (Factory, Spec) {
	t.Helper()
	s, spec := specFixture(t)
	f := Factory{Store: s, Config: Config{Runtime: "probe", Agents: []AgentConfig{
		{Name: "architect", Role: "architect"}, {Name: "architect-2", Role: "architect"},
		{Name: "dispatcher", Role: "dispatcher"}, {Name: "worker-1", Role: "worker", Family: "openai"},
	}}}
	return f, spec
}

// specFile writes text under dir so the path resolves like a real freeze argument.
func specFile(t *testing.T, dir, text string) string {
	t.Helper()
	path := filepath.Join(dir, "repo", "docs", "design", "idea", "spec.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// freeze returns the result and, for a rejection, its reason as an error.
func freeze(t *testing.T, f Factory, spec Spec, path, text string, want int) (store.Result, error) {
	t.Helper()
	homes, err := f.ArchitectHomes(f.Store.DB)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.Store.Write(context.Background(), store.Request{Actor: "human/terminal", Command: "spec freeze"}, func(tx *store.Tx) (string, error) {
		return spec.Freeze(tx, text, FreezeArgs{Path: path, Architects: homes,
			ReadTickets: func() ([]byte, error) {
				data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "tickets.toml"))
				if os.IsNotExist(err) {
					return nil, nil
				}
				return data, err
			},
			Cut: func(tx *store.Tx, data []byte) (string, error) { return f.AddTickets(tx, data) },
		})
	})
	code := result.Code
	if err != nil {
		code = store.ExitCode(err)
	}
	if code != want {
		t.Fatalf("freeze %s: %+v, %v code=%d want=%d", path, result, err, code, want)
	}
	if err == nil && code != 0 {
		err = errors.New(result.Result)
	}
	return result, err
}

func ask(t *testing.T, f Factory, name, question string) string {
	t.Helper()
	return ticketWrite(t, f, name, "ask", func(tx *store.Tx) (string, error) {
		return f.Ask(tx, Actor{name, "architect"}, question, AskArgs{})
	}, 0).Result
}

func TestArchitectHomes(t *testing.T) {
	f, _ := cutFactory(t)
	homes, err := f.ArchitectHomes(f.Store.DB)
	if err != nil || len(homes) != 2 || homes["architect"] != filepath.Join(f.Store.Home, "homes", f.Store.Key, "architect") {
		t.Fatalf("homes=%v, %v", homes, err)
	}
	if _, err := f.Store.DB.Exec(`INSERT INTO kv(key,value) VALUES('agent_config:architect-2','{"name":"architect-2","role":"worker"}')`); err != nil {
		t.Fatal(err)
	}
	if homes, err = f.ArchitectHomes(f.Store.DB); err != nil || len(homes) != 1 {
		t.Fatalf("applied role ignored: %v, %v", homes, err)
	}
}

func TestFreezeWithoutTicketsKeepsCutPending(t *testing.T) {
	f, spec := cutFactory(t)
	homes, _ := f.ArchitectHomes(f.Store.DB)
	ask(t, f, "architect", "Which store?")
	ask(t, f, "architect", "Handover: spec ready")
	ask(t, f, "architect-2", "Other idea?")
	text := "[S-1] One\n[S-2] Two\n"
	path := specFile(t, homes["architect"], text)
	freeze(t, f, spec, path, text, 0)
	wantState(t, f, "idea", "SELECT value FROM kv WHERE key='spec_slug:v1'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")

	wantState(t, f, "N-1:answered:frozen as v1:human/terminal:,N-2:answered:frozen as v1:human/terminal:,N-3:open:::",
		"SELECT group_concat(id||':'||state||':'||COALESCE(answer,'')||':'||COALESCE(answered_by,'')||':'||COALESCE(answer_source,''),',') FROM (SELECT * FROM item ORDER BY id)")
	wantState(t, f, "0", "SELECT count(*) FROM taste")
	wantState(t, f, "cut_pending:architect=v1", "SELECT group_concat(key||'='||value) FROM kv WHERE key LIKE 'cut_pending:%'")
	wantState(t, f, "architect:spec v1 frozen; cut tickets", "SELECT group_concat(agent||':'||text) FROM outbox WHERE agent LIKE 'architect%'")

	// Identical text stays a no-op even while the cut is pending, with no second doorbell.
	if r, _ := freeze(t, f, spec, path, text, 0); r.Result != "no-op" {
		t.Fatalf("identical freeze=%+v", r)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text LIKE 'spec v% frozen; cut tickets'")

	// No ticket is live, so the pending cut alone refuses a new version.
	next := "[S-1] Next\n"
	if _, err := freeze(t, f, spec, specFile(t, t.TempDir(), next), next, 3); err == nil || !strings.Contains(err.Error(), "tickets of v1 not yet cut by architect") {
		t.Fatalf("refusal=%v", err)
	}
	wantState(t, f, "1", "SELECT MAX(version) FROM spec")
	if _, err := f.Store.DB.Exec("DELETE FROM kv WHERE key='cut_pending:architect'"); err != nil {
		t.Fatal(err)
	}
	freeze(t, f, spec, specFile(t, t.TempDir(), next), next, 0)
	wantState(t, f, "2", "SELECT MAX(version) FROM spec")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text LIKE 'spec v% frozen; cut tickets'")
	wantState(t, f, "open", "SELECT state FROM item WHERE id='N-3'")
}

func TestFreezeOutsideArchitectHomeIgnoresTickets(t *testing.T) {
	f, spec := cutFactory(t)
	ask(t, f, "architect", "Which store?")
	text := "[S-1] One\n"
	path := specFile(t, t.TempDir(), text)
	handoverTickets(t, path, "invalid TOML [")
	freeze(t, f, spec, path, text, 0)
	wantState(t, f, "open", "SELECT state FROM item WHERE id='N-1'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox")
	wantState(t, f, "0", "SELECT count(*) FROM ticket")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
	wantState(t, f, "idea", "SELECT value FROM kv WHERE key='spec_slug:v1'")
}

func TestFreezeChecksRefreezeBeforeReadingTickets(t *testing.T) {
	for _, reason := range []string{"identical text", "live tickets", "pending cut"} {
		t.Run(reason, func(t *testing.T) {
			f, spec := cutFactory(t)
			homes, err := f.ArchitectHomes(f.Store.DB)
			if err != nil {
				t.Fatal(err)
			}
			text := "[S-1] One\n"
			path := specFile(t, homes["architect"], text)
			first := path
			if reason == "live tickets" {
				first = specFile(t, t.TempDir(), text)
			}
			freeze(t, f, spec, first, text, 0)
			if reason == "live tickets" {
				ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) {
					return f.AddTickets(tx, []byte("[[ticket]]\nid='T-1'\nowns=['S-1']\n"))
				}, 0)
			}
			code := 0
			if reason != "identical text" {
				text = "[S-1] Changed\n"
				code = 3
			}
			result := specWrite(t, f.Store, func(tx *store.Tx) (string, error) {
				return spec.Freeze(tx, text, FreezeArgs{Path: path, Architects: homes, ReadTickets: func() ([]byte, error) {
					t.Fatal("read tickets before refreeze checks")
					return nil, nil
				}})
			}, code)
			if code == 0 && result.Result != "no-op" {
				t.Fatalf("identical freeze=%+v", result)
			}
			wantState(t, f, "1", "SELECT count(*) FROM spec")
		})
	}
}

func TestFreezeRefusedByLiveTicketsHasNoEffects(t *testing.T) {
	f, spec := cutFactory(t)
	homes, _ := f.ArchitectHomes(f.Store.DB)
	freeze(t, f, spec, specFile(t, t.TempDir(), "[S-1] One\n"), "[S-1] One\n", 0)
	ticketWrite(t, f, "dispatcher", "ticket add", func(tx *store.Tx) (string, error) {
		return f.AddTickets(tx, []byte("[[ticket]]\nid='T-1'\nowns=['S-1']\n"))
	}, 0)
	ask(t, f, "architect", "Handover: ready")
	text := "[S-1] Two\n"
	if _, err := freeze(t, f, spec, specFile(t, homes["architect"], text), text, 3); err == nil || !strings.Contains(err.Error(), "live tickets prevent refreeze") {
		t.Fatalf("refusal=%v", err)
	}
	wantState(t, f, "open", "SELECT state FROM item WHERE id='N-1'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE agent='architect'")
}

func TestTicketAddClearsCutPending(t *testing.T) {
	f, spec := cutFactory(t)
	freeze(t, f, spec, specFile(t, t.TempDir(), "[S-1] One\n[S-2] Two\n"), "[S-1] One\n[S-2] Two\n", 0)
	if _, err := f.Store.DB.Exec("INSERT INTO kv(key,value) VALUES('cut_pending:architect','v1'),('cut_pending:architect-2','v1')"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"[[ticket]]\nid='T-1'\nowns=['S-1']\n", "not toml ["} {
		ticketWrite(t, f, "architect", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(bad)) }, 3)
	}
	wantState(t, f, "2", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
	wantState(t, f, "0", "SELECT count(*) FROM ticket")

	ticketWrite(t, f, "dispatcher", "ticket add", func(tx *store.Tx) (string, error) {
		return f.AddTickets(tx, []byte("[[ticket]]\nid='T-1'\nowns=['S-1','S-2']\n"))
	}, 0)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
	wantState(t, f, "restart_pending:architect=cut,restart_pending:architect-2=cut", "SELECT group_concat(key||'='||value) FROM (SELECT * FROM kv WHERE key LIKE 'restart_pending:%' ORDER BY key)")

	// An add with nothing pending sets nothing.
	if _, err := f.Store.DB.Exec("DELETE FROM kv WHERE key LIKE 'restart_pending:%'"); err != nil {
		t.Fatal(err)
	}
	ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) {
		return f.AddTickets(tx, []byte("[[ticket]]\nid='T-2'\nowns=[]\n"))
	}, 0)
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
}

func TestAnswerRingsArchitect(t *testing.T) {
	f, spec := cutFactory(t)
	freeze(t, f, spec, specFile(t, t.TempDir(), "[S-1] One\n"), "[S-1] One\n", 0)
	human, dispatcher := Actor{"human/terminal", "human"}, Actor{"dispatcher", "dispatcher"}
	answer := func(actor Actor, id, text string, rule ...string) {
		t.Helper()
		ticketWrite(t, f, actor.Name, "answer", func(tx *store.Tx) (string, error) { return f.Answer(tx, actor, id, text, "", "", rule...) }, 0)
	}
	ask(t, f, "architect", "Handover: spec ready")
	answer(human, "N-1", "revise: tighten S-2\nand the data model")
	wantState(t, f, "architect:N-1 answered: revise: tighten S-2\nand the data model", "SELECT group_concat(agent||':'||text) FROM outbox")
	wantState(t, f, "1", "SELECT count(*) FROM taste")

	ticketWrite(t, f, "dispatcher", "taste promote", func(tx *store.Tx) (string, error) { return f.Taste(tx, dispatcher, "promote", "1", "T1") }, 0)
	ask(t, f, "architect-2", "Which store?")
	answer(dispatcher, "N-2", "sqlite", "T1")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='architect-2' AND text='N-2 answered: sqlite'")

	var dead string
	ticketWrite(t, f, "pass", "dead", func(tx *store.Tx) (string, error) {
		var err error
		dead, err = addItem(tx, "dead", "", "worker-1 silent since spawn", false)
		return dead, err
	}, 0)
	before := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox")
	answer(human, dead, "restarted it")
	wantState(t, f, before, "SELECT count(*) FROM outbox")
}

func handoverTickets(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "tickets.toml"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func fakeFreezeRuntime(t *testing.T, f Factory) (Factory, string) {
	t.Helper()
	bin, runtimeDir := t.TempDir(), t.TempDir()
	cmd := exec.Command("go", "build", "-o", filepath.Join(bin, "jax-runtime-fake"), "../../cmd/jax-runtime-fake")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake runtime: %v: %s", err, out)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("JAX_FAKE_DIR", runtimeDir)
	forge := `#!/bin/sh
cat >/dev/null
case "$1" in
landed) printf '{"state":"open","head":"head"}';;
checks) printf '{"state":"green"}';;
capabilities) printf '{"contract":1,"ops":[]}';;
*) printf '{}';;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "jax-forge-review-test"), []byte(forge), 0700); err != nil {
		t.Fatal(err)
	}
	f.Config.Forge = "review-test"
	f.Config.Runtime = "fake"
	f.Config.TestClock = true
	return f, runtimeDir
}

func TestFreezeCutsTicketsFromHandover(t *testing.T) {
	for _, tc := range []struct {
		name, text, tickets, ids, rangeText string
	}{
		{"one", "[S-1] One\n", "[[ticket]]\nid='T-1'\nowns=['S-1']\n", "T-1", "T-1"},
		{"three", "[S-1] One\n[S-2] Two\n[S-3] Three\n", "[[ticket]]\nid='T-1'\nowns=['S-1']\n[[ticket]]\nid='T-2'\nowns=['S-2']\ndeps=['T-1']\n[[ticket]]\nid='T-3'\nowns=['S-3']\ndeps=['T-2']\n", "T-1,T-2,T-3", "T-1..T-3"},
		{"file order", "[S-1] One\n[S-2] Two\n[S-3] Three\n", "[[ticket]]\nid='T-1'\nowns=['S-1']\n[[ticket]]\nid='T-3'\nowns=['S-3']\ndeps=['T-1']\n[[ticket]]\nid='T-2'\nowns=['S-2']\ndeps=['T-3']\n", "T-1,T-3,T-2", "T-1..T-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, spec := cutFactory(t)
			f, _ = fakeFreezeRuntime(t, f)
			origin := t.TempDir()
			gitSpec(t, origin, "init", "--bare", "-q")
			repo := filepath.Dir(f.Store.RepoPath)
			gitSpec(t, repo, "remote", "add", "origin", origin)
			branch := gitSpec(t, repo, "symbolic-ref", "--short", "HEAD")
			gitSpec(t, repo, "push", "-qu", "origin", "HEAD")
			gitSpec(t, origin, "symbolic-ref", "HEAD", "refs/heads/"+branch)
			homes, err := f.ArchitectHomes(f.Store.DB)
			if err != nil {
				t.Fatal(err)
			}
			ask(t, f, "architect", "Handover: spec ready")
			path := specFile(t, homes["architect"], tc.text)
			handoverTickets(t, path, tc.tickets)
			freeze(t, f, spec, path, tc.text, 0)
			wantState(t, f, "1", "SELECT count(*) FROM spec")
			wantState(t, f, tc.ids, "SELECT group_concat(id) FROM (SELECT id FROM ticket ORDER BY rowid)")
			wantState(t, f, "0", "SELECT count(*) FROM ticket WHERE epoch<>1 OR spec_read<>1 OR status<>'open' OR owner IS NOT NULL")
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
			wantState(t, f, "cut", "SELECT value FROM kv WHERE key='restart_pending:architect'")
			wantState(t, f, "idea", "SELECT value FROM kv WHERE key='spec_slug:v1'")
			wantState(t, f, "spec v1 frozen; tickets "+tc.rangeText+" cut", "SELECT text FROM outbox WHERE agent='architect'")
			wantState(t, f, "answered:frozen as v1", "SELECT state||':'||answer FROM item WHERE id='N-1'")
			wantState(t, f, "1", "SELECT count(*) FROM log WHERE command='spec freeze' AND result='applied'")
			wantState(t, f, "0", "SELECT count(*) FROM log WHERE command='ticket add'")
			if data, err := os.ReadFile(filepath.Join(spec.Dir, "v1.md")); err != nil || string(data) != tc.text {
				t.Fatalf("published=%q, %v", data, err)
			}
			// A repeated freeze must not attempt to add the same tickets again.
			if r, _ := freeze(t, f, spec, path, tc.text, 0); r.Result != "no-op" {
				t.Fatalf("repeated freeze=%+v", r)
			}
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='architect'")
			if err := f.Pass(context.Background(), "", io.Discard); err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "assigned:worker-1", "SELECT status||':'||owner FROM ticket WHERE id='T-1'")
		})
	}
}

func TestFreezeRejectsInvalidTicketsWithoutWriting(t *testing.T) {
	for _, tc := range []struct{ name, data, reason string }{
		{"uncovered", "[[ticket]]\nid='T-1'\nowns=['S-1']\n", "uncovered spec items: S-2"},
		{"duplicate", "[[ticket]]\nid='T-1'\nowns=['S-1']\n[[ticket]]\nid='T-1'\nowns=['S-2']\n", "duplicate ticket: T-1"},
		{"toml", "invalid TOML [", "invalid tickets:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, spec := cutFactory(t)
			homes, err := f.ArchitectHomes(f.Store.DB)
			if err != nil {
				t.Fatal(err)
			}
			ask(t, f, "architect", "Handover: spec ready")
			text := "[S-1] One\n[S-2] Two\n"
			path := specFile(t, homes["architect"], text)
			handoverTickets(t, path, tc.data)
			_, err = freeze(t, f, spec, path, text, 3)
			if err == nil || !strings.HasPrefix(err.Error(), "rejected:tickets.toml: "+tc.reason) {
				t.Fatalf("rejection=%v", err)
			}
			wantState(t, f, "0", "SELECT count(*) FROM spec")
			wantState(t, f, "0", "SELECT count(*) FROM ticket")
			wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%' OR key LIKE 'restart_pending:%' OR key LIKE 'spec_slug:%'")
			wantState(t, f, "0", "SELECT count(*) FROM outbox")
			wantState(t, f, "open", "SELECT state FROM item WHERE id='N-1'")
			if _, err := os.Stat(filepath.Join(spec.Dir, "v1.md")); !os.IsNotExist(err) {
				t.Fatalf("rejected freeze published a file: %v", err)
			}
			// A corrected handover can freeze the same version without a stray file.
			handoverTickets(t, path, ticketsTOML)
			freeze(t, f, spec, path, text, 0)
			wantState(t, f, "1", "SELECT MAX(version) FROM spec")
			wantState(t, f, "2", "SELECT count(*) FROM ticket")
		})
	}
}

func TestFreezeCutRestartsArchitect(t *testing.T) {
	f, spec := cutFactory(t)
	f, runtimeDir := fakeFreezeRuntime(t, f)
	ensureTestOrigin(t, f)
	f.Config.Agents = []AgentConfig{{Name: "architect", Role: "architect", CLI: []string{"agent"}}}
	agentsPass(t, f)
	setRuntimeState := func(value string) {
		t.Helper()
		path := filepath.Join(runtimeDir, "state.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var state map[string]map[string]any
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		handle := specValue(t, f.Store.DB, "SELECT handle FROM agent WHERE name='architect'")
		if state[handle] == nil {
			t.Fatalf("fake runtime missing %s", handle)
		}
		state[handle]["state"] = value
		data, err = json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	runtimeCalls := func(op string) int {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(runtimeDir, "log.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), `"op":"`+op+`"`)
	}
	ask(t, f, "architect", "Handover: spec ready")
	homes, err := f.ArchitectHomes(f.Store.DB)
	if err != nil {
		t.Fatal(err)
	}
	text := "[S-1] One\n"
	path := specFile(t, homes["architect"], text)
	handoverTickets(t, path, "[[ticket]]\nid='T-1'\nowns=['S-1']\n")
	freeze(t, f, spec, path, text, 0)
	finished := `SELECT count(*) FROM item WHERE created_by='architect' AND body LIKE 'Handover:%' AND state='answered' AND answer='frozen as v1' AND NOT EXISTS(SELECT 1 FROM kv WHERE key IN ('cut_pending:architect','restart_pending:architect'))`
	wantState(t, f, "0", finished)
	setRuntimeState("working")
	agentsPass(t, f)
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='restart'")
	wantState(t, f, "cut", "SELECT value FROM kv WHERE key='restart_pending:architect'")
	if runtimeCalls("stop") != 0 || runtimeCalls("spawn") != 1 {
		t.Fatal("busy architect restarted")
	}
	setNow(t, 1)
	setRuntimeState("idle")
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE actor='architect' AND kind='restart' AND json_extract(detail,'$.reason')='cut'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key='restart_pending:architect'")
	wantState(t, f, "1", finished)
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='restart'")
	if runtimeCalls("stop") != 1 || runtimeCalls("spawn") != 2 {
		t.Fatalf("restart calls: stop=%d spawn=%d", runtimeCalls("stop"), runtimeCalls("spawn"))
	}
}

func TestExplicitTicketsOverrideArchitectSibling(t *testing.T) {
	f, spec := cutFactory(t)
	homes, err := f.ArchitectHomes(f.Store.DB)
	if err != nil {
		t.Fatal(err)
	}
	path := specFile(t, homes["architect"], "[S-1] Approved task\n")
	tickets := filepath.Join(t.TempDir(), "approved.toml")
	writeFile(t, tickets, []byte("[[ticket]]\nid='T-1'\nowns=['S-1']\n"))
	result, err := f.Store.Write(context.Background(), store.Request{Actor: "human/terminal", Command: "spec freeze"}, func(tx *store.Tx) (string, error) {
		return spec.Freeze(tx, "[S-1] Approved task\n", FreezeArgs{Path: path, Architects: homes, TicketsPath: tickets,
			ReadTickets: func() ([]byte, error) { t.Fatal("read sibling despite explicit tickets"); return nil, nil },
			Cut:         func(tx *store.Tx, data []byte) (string, error) { return f.AddTickets(tx, data) },
		})
	})
	if err != nil || result.Code != 0 {
		t.Fatalf("freeze=%+v %v", result, err)
	}
	wantState(t, f, "T-1", "SELECT id FROM ticket")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
	wantState(t, f, "cut", "SELECT value FROM kv WHERE key='restart_pending:architect'")
	wantState(t, f, "spec v1 frozen; tickets T-1 cut", "SELECT text FROM outbox WHERE agent='architect'")
}

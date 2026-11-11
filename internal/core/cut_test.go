package core

import (
	"context"
	"errors"
	"os"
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
		return spec.Freeze(tx, text, FreezeArgs{Path: path, Architects: homes})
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

func TestFreezeUnderArchitectHomeHandsOverTheCut(t *testing.T) {
	f, spec := cutFactory(t)
	homes, _ := f.ArchitectHomes(f.Store.DB)
	ask(t, f, "architect", "Which store?")
	ask(t, f, "architect", "Handover: spec ready")
	ask(t, f, "architect-2", "Other idea?")
	text := "[S-1] One\n[S-2] Two\n"
	path := specFile(t, homes["architect"], text)
	freeze(t, f, spec, path, text, 0)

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

func TestFreezeElsewhereSetsNothing(t *testing.T) {
	f, spec := cutFactory(t)
	ask(t, f, "architect", "Which store?")
	text := "[S-1] One\n"
	freeze(t, f, spec, specFile(t, t.TempDir(), text), text, 0)
	wantState(t, f, "open", "SELECT state FROM item WHERE id='N-1'")
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
	wantState(t, f, "0", "SELECT count(*) FROM outbox")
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

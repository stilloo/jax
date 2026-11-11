package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestArchitectPermissions(t *testing.T) {
	architect := Actor{"architect", "architect"}
	cases := []struct {
		actor         Actor
		command       string
		args          PermissionArgs
		ok, violation bool
	}{
		{architect, "ask", PermissionArgs{}, true, false},
		{Actor{"dispatcher", "dispatcher"}, "ask", PermissionArgs{}, false, false},
		{Actor{"human/terminal", "human"}, "ask", PermissionArgs{}, false, false},
		{Actor{"worker-1", "worker"}, "ask", PermissionArgs{}, false, false},
		{architect, "ticket add", PermissionArgs{}, true, false},
		{Actor{"dispatcher", "dispatcher"}, "ticket add", PermissionArgs{}, true, false},
		{Actor{"human/terminal", "human"}, "ticket add", PermissionArgs{}, true, true},
		{Actor{"worker-1", "worker"}, "ticket add", PermissionArgs{}, false, false},
		{architect, "req start", PermissionArgs{Owner: "worker-1", Claim: 1, CurrentClaim: 1}, false, false},
		{architect, "send", PermissionArgs{}, true, false},
		{architect, "inbox", PermissionArgs{}, true, false},
		{architect, "spec propose", PermissionArgs{}, true, false},
		{architect, "answer", PermissionArgs{ItemKind: "question", Source: "doc"}, false, false},
		{architect, "assign", PermissionArgs{TicketStatus: "open"}, false, false},
		{architect, "review", PermissionArgs{}, false, false},
		{architect, "pass", PermissionArgs{}, false, false},
		{architect, "spec freeze", PermissionArgs{}, false, false},
		{architect, "peek", PermissionArgs{}, false, false},
	}
	for _, tc := range cases {
		ok, violation := Allowed(tc.actor, tc.command, tc.args)
		if ok != tc.ok || violation != tc.violation {
			t.Errorf("%s %s => ok=%t violation=%t; want %t %t", tc.actor.Role, tc.command, ok, violation, tc.ok, tc.violation)
		}
	}
}

func TestConfigAcceptsArchitects(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	text := "[[agent]]\nname='architect'\nrole='architect'\n[[agent]]\nname='architect-2'\nrole='architect'\n[[agent]]\nname='dispatcher'\nrole='dispatcher'\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := LoadConfig()
	if err != nil || len(config.Agents) != 3 || config.Agents[1].Role != "architect" {
		t.Fatalf("config=%+v, %v", config, err)
	}
	text += "[[agent]]\nname='architect'\nrole='architect'\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("JAX_HOME"), "config.toml"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "duplicate agent name") {
		t.Fatalf("duplicate architect accepted: %v", err)
	}
}

func architectFactory(t *testing.T) Factory {
	t.Helper()
	f := ticketFixture(t)
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "architect", Role: "architect"})
	return f
}

func TestAskCreatesTicketlessQuestion(t *testing.T) {
	f := architectFactory(t)
	architect := Actor{"architect", "architect"}
	ask := func(actor Actor, question string, args AskArgs, want int) store.Result {
		return ticketWrite(t, f, actor.Name, "ask", func(tx *store.Tx) (string, error) { return f.Ask(tx, actor, question, args) }, want)
	}
	if r := ask(architect, "Which store?", AskArgs{Urgent: true, Options: []string{"sqlite", "postgres"}}, 0); r.Result != "N-1" {
		t.Fatalf("ask result=%+v", r)
	}
	wantState(t, f, "question||Which store?\n1. sqlite\n2. postgres|1|1|architect|open|2026-11-05T00:00:00Z",
		"SELECT kind||'|'||COALESCE(ticket,'')||'|'||body||'|'||spec_version||'|'||urgent||'|'||created_by||'|'||state||'|'||created_at FROM item WHERE id='N-1'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE id='N-1' AND ticket IS NULL")
	if r := ask(architect, "Plain?", AskArgs{}, 0); r.Result != "N-2" {
		t.Fatalf("ask result=%+v", r)
	}
	wantState(t, f, "Plain?|0", "SELECT body||'|'||urgent FROM item WHERE id='N-2'")
	ask(Actor{"dispatcher", "dispatcher"}, "No", AskArgs{}, 3)
	ask(Actor{"human/terminal", "human"}, "No", AskArgs{}, 3)
	ask(Actor{"worker-1", "worker"}, "No", AskArgs{}, 3)
	wantState(t, f, "2", "SELECT count(*) FROM item")

	if err := f.passDispatcher(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text='new: N-1, N-2; run jax needs-you'")

	n, err := f.NeedsYou(context.Background())
	if err != nil || len(n.Items) != 2 || n.Items[0].Ticket != "" || n.Items[0].CreatedBy != "architect" {
		t.Fatalf("needs-you=%+v, %v", n, err)
	}
}

func TestAskNeedsYouText(t *testing.T) {
	f := architectFactory(t)
	architect := Actor{"architect", "architect"}
	ticketWrite(t, f, "architect", "ask", func(tx *store.Tx) (string, error) {
		return f.Ask(tx, architect, "Which?", AskArgs{Urgent: true, Options: []string{"a"}})
	}, 0)
	var text strings.Builder
	if err := f.digest(context.Background(), Actor{"dispatcher", "dispatcher"}, false, &text); err != nil {
		t.Fatal(err)
	}
	if got := text.String(); !strings.HasPrefix(got, "N-1 question (architect) [urgent]\nWhich?\n1. a\n\n") {
		t.Fatalf("needs-you text=%q", got)
	}
	text.Reset()
	if err := f.digest(context.Background(), Actor{"dispatcher", "dispatcher"}, true, &text); err != nil {
		t.Fatal(err)
	}
	if got := text.String(); !strings.Contains(got, `"id":"N-1","kind":"question","ticket":"","body":"Which?\n1. a","spec_version":1,"urgent":true,"created_at":"2026-11-05T00:00:00Z","created_by":"architect"`) {
		t.Fatalf("needs-you json=%s", got)
	}
}

func TestInboxAllKeepsReadState(t *testing.T) {
	f := architectFactory(t)
	architect := Actor{"architect", "architect"}
	send := func(text string) {
		ticketWrite(t, f, "human/terminal", "send", func(tx *store.Tx) (string, error) {
			return f.Send(tx, Actor{"human/terminal", "human"}, "architect", text, SendArgs{})
		}, 0)
	}
	inbox := func(all bool) string {
		var text string
		ticketWrite(t, f, "architect", "inbox", func(tx *store.Tx) (string, error) {
			var err error
			if all {
				text, err = f.InboxAll(tx, architect)
			} else {
				text, err = f.Inbox(tx, architect)
			}
			return "applied", err
		}, 0)
		return text
	}
	send("add rate limits")
	if got := inbox(false); got != "M-1 from human/terminal\nadd rate limits\n\n" {
		t.Fatalf("inbox=%q", got)
	}
	readAt := specValue(t, f.Store.DB, "SELECT read_at FROM message WHERE id='M-1'")
	setNow(t, 5)
	send("context")
	if got := inbox(true); got != "M-1 from human/terminal\nadd rate limits\n\nM-2 from human/terminal\ncontext\n\n" {
		t.Fatalf("inbox --all=%q", got)
	}
	wantState(t, f, readAt, "SELECT read_at FROM message WHERE id='M-1'")
	wantState(t, f, "1", "SELECT count(*) FROM message WHERE id='M-2' AND read_at IS NULL")
	if got := inbox(false); got != "M-2 from human/terminal\ncontext\n\n" {
		t.Fatalf("inbox after --all=%q", got)
	}
}

func TestPassNeverAssignsArchitect(t *testing.T) {
	f := remoteFactory(t)
	f.Config.Agents = []AgentConfig{{Name: "architect", Role: "architect"}, {Name: "dispatcher", Role: "dispatcher"}}
	runBookkeep(t, f, f.EnsureAgents)
	wantState(t, f, "running", "SELECT desired FROM agent WHERE name='architect'")
	if err := f.passAssign(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "2", "SELECT count(*) FROM ticket WHERE status='open' AND owner IS NULL")
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "worker-1", Role: "worker", Family: "openai"})
	runBookkeep(t, f, f.EnsureAgents)
	if err := f.passAssign(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "worker-1", "SELECT owner FROM ticket WHERE id='T-1'")
}

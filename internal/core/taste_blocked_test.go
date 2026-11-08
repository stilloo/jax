package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestTasteRulesPromoteStrikeAndAnswer(t *testing.T) {
	f := inProgressFixture(t)
	request(t, f, "needs-user", RequestArgs{Claim: 1, Question: "Which?"}, 0)
	ticketWrite(t, f, "human", "answer", func(tx *store.Tx) (string, error) {
		return f.Answer(tx, Actor{"human", "human"}, "N-1", "yes", "because", "")
	}, 0)
	taste := func(actor Actor, op, line, rule string, want int) {
		ticketWrite(t, f, actor.Name, "taste "+op, func(tx *store.Tx) (string, error) { return f.Taste(tx, actor, op, line, rule) }, want)
	}
	human := Actor{"human", "human"}
	taste(human, "promote", "1", "T1", 0)
	taste(human, "promote", "1", "T2", 3)
	taste(human, "promote", "1", "T1", 0)
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := addItem(tx, "question", "T-1", "again?", false); return err })
	ticketWrite(t, f, "dispatcher", "answer", func(tx *store.Tx) (string, error) {
		return f.Answer(tx, Actor{"dispatcher", "dispatcher"}, "N-2", "yes", "", "", "T1")
	}, 0)
	wantState(t, f, "rule:T1", "SELECT answer_source FROM item WHERE id='N-2'")
	taste(human, "strike", "", "T1", 0)
	if r := ticketWrite(t, f, "human", "taste strike", func(tx *store.Tx) (string, error) { return f.Taste(tx, human, "strike", "", "T1") }, 0); r.Result != "no-op" {
		t.Fatal(r)
	}
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='taste' AND result='struck' AND detail='T1 Which?'")
	wantState(t, f, "0", "SELECT count(*) FROM taste WHERE rule IS NOT NULL")
	taste(human, "promote", "1", "T1", 3)
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := addItem(tx, "question", "T-1", "third?", false); return err })
	ticketWrite(t, f, "dispatcher", "answer", func(tx *store.Tx) (string, error) {
		return f.Answer(tx, Actor{"dispatcher", "dispatcher"}, "N-3", "yes", "", "", "T1")
	}, 3)
	if err := f.Export(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(f.Store.Path), "export", "taste.md"))
	if err != nil || !strings.Contains(string(data), "Struck") || !strings.Contains(string(data), "T1 Which?") {
		t.Fatal(string(data), err)
	}
	for _, tc := range []struct{ line, rule string }{{"999", "T2"}, {"bad", "T2"}, {"1", "bad"}} {
		taste(human, "promote", tc.line, tc.rule, 3)
	}
}
func TestBlockedRequestKeepsDoneAndIsContentNoop(t *testing.T) {
	for _, done := range []bool{false, true} {
		t.Run(map[bool]string{false: "in_progress", true: "done"}[done], func(t *testing.T) {
			f := inProgressFixture(t)
			if done {
				execState(t, f, "UPDATE ticket SET status='done',done_ref='ref',done_head_sha='head',done_spec_version=1,done_family='openai' WHERE id='T-1'")
			}
			args := RequestArgs{Claim: 1, Question: "build fails"}
			request(t, f, "blocked", args, 0)
			wantState(t, f, "blocked", "SELECT status FROM ticket WHERE id='T-1'")
			wantState(t, f, "build fails/1", "SELECT body||'/'||spec_version FROM item WHERE kind='blocked' AND ticket='T-1'")
			if done {
				wantState(t, f, "ref/head/1/openai", "SELECT done_ref||'/'||done_head_sha||'/'||done_spec_version||'/'||done_family FROM ticket WHERE id='T-1'")
			}
			before := domainSnapshot(t, f.Store)
			if r := request(t, f, "blocked", args, 0); r.Result != "no-op" {
				t.Fatal(r)
			}
			if before != domainSnapshot(t, f.Store) {
				t.Fatal("blocked retry changed state")
			}
			request(t, f, "blocked", RequestArgs{Claim: 2, Question: "build fails"}, 3)
		})
	}
	f := assignedFixture(t)
	request(t, f, "blocked", RequestArgs{Claim: 1, Question: "why"}, 3)
}

func TestTasteRejectsActiveDuplicatesAndRuleSourceConflict(t *testing.T) {
	f := inProgressFixture(t)
	runBookkeep(t, f, func(tx *store.Tx) error {
		if err := tx.Taste("", "one", "yes", "why"); err != nil {
			return err
		}
		if err := tx.Taste("", "two", "no", "why"); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE taste SET rule='T9' WHERE id=1")
		return err
	})
	ticketWrite(t, f, "human", "taste promote", func(tx *store.Tx) (string, error) { return f.Taste(tx, Actor{"human", "human"}, "promote", "2", "T9") }, 3)
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := addItem(tx, "question", "T-1", "question", false); return err })
	ticketWrite(t, f, "dispatcher", "answer", func(tx *store.Tx) (string, error) {
		return f.Answer(tx, Actor{"dispatcher", "dispatcher"}, "N-1", "yes", "", "docs", "T9")
	}, 3)
}

func TestRuleAnswerRequiresQuestion(t *testing.T) {
	f := inProgressFixture(t)
	runBookkeep(t, f, func(tx *store.Tx) error {
		if err := tx.Taste("", "fork", "pick", "why"); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE taste SET rule='T1'"); err != nil {
			return err
		}
		_, err := addItem(tx, "blocked", "T-1", "why", false)
		return err
	})
	ticketWrite(t, f, "human", "answer", func(tx *store.Tx) (string, error) {
		return f.Answer(tx, Actor{"human", "human"}, "N-1", "yes", "", "", "T1")
	}, 3)
}

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/roles"
)

var decisionHuman = Actor{"human/terminal", "human"}
var decisionWorker = Actor{"worker-1", "worker"}

func decide(t *testing.T, f Factory, actor Actor, ticket, text string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, actor.Name, "decide", func(tx *store.Tx) (string, error) { return f.Decide(tx, actor, ticket, text) }, code)
}
func ackDecision(t *testing.T, f Factory, actor Actor, target string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, actor.Name, "ack", func(tx *store.Tx) (string, error) { return f.Ack(tx, actor, target) }, code)
}
func overrule(t *testing.T, f Factory, id, text string) store.Result {
	t.Helper()
	return answerItem(t, f, decisionHuman, id, text, "", "human instruction", 0)
}
func decisionSnapshot(t *testing.T, f Factory) string {
	t.Helper()
	snapshot := domainSnapshot(t, f.Store)
	for _, table := range []string{"kv", "review_set", "review_request"} {
		rows, err := f.Store.DB.Query("SELECT * FROM " + table + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			refs := make([]any, len(columns))
			for i := range values {
				refs[i] = &values[i]
			}
			if err := rows.Scan(refs...); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			snapshot += "\n" + table + ":" + string(data)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return snapshot
}
func decisionScheduler(t *testing.T, f Factory) Factory {
	t.Helper()
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "planner", Role: "scheduler"})
	execState(t, f, "INSERT INTO kv(key,value) VALUES('schedule_mode','agent') ON CONFLICT(key) DO UPDATE SET value='agent'")
	return f
}

func TestDecidePermissions(t *testing.T) {
	for _, mode := range []string{"pass", "agent"} {
		for _, actor := range []Actor{decisionWorker, {"worker-2", "worker"}, {"architect", "architect"}, {"judge", "reviewer"}, decisionHuman, {"timer", "timer"}, {"pass", "pass"}, {"dispatcher", "dispatcher"}, {"planner", "scheduler"}} {
			t.Run(mode+"/"+actor.Name, func(t *testing.T) {
				f := decisionScheduler(t, assignedFixture(t))
				execState(t, f, "UPDATE kv SET value=? WHERE key='schedule_mode'", mode)
				before := decisionSnapshot(t, f)
				code := 3
				if actor == decisionWorker || actor.Role == "dispatcher" || actor.Role == "scheduler" && mode == "agent" {
					code = 0
				}
				decide(t, f, actor, "T-1", "Use a map", code)
				if code != 0 && decisionSnapshot(t, f) != before {
					t.Fatal("refusal changed state")
				}
			})
		}
	}
}
func TestDecideRecordsItem(t *testing.T) {
	f := assignedFixture(t)
	before := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox")
	got := decide(t, f, decisionWorker, "T-1", "Use a map", 0)
	if got.Result != "N-1" {
		t.Fatal(got)
	}
	wantState(t, f, "decision/T-1/Use a map/worker-1/open", "SELECT kind||'/'||ticket||'/'||body||'/'||created_by||'/'||state FROM item WHERE id='N-1'")
	wantState(t, f, before, "SELECT count(*) FROM outbox")
	snapshot := decisionSnapshot(t, f)
	if decide(t, f, decisionWorker, "T-1", "Use a map", 0).Result != "no-op" || decisionSnapshot(t, f) != snapshot {
		t.Fatal("retry changed state")
	}
	if got := decide(t, f, decisionWorker, "T-1", " \n\t", 3); got.Result != "rejected:decision needs text" {
		t.Fatal(got)
	}
	if decisionSnapshot(t, f) != snapshot {
		t.Fatal("blank decision changed state")
	}
	decide(t, f, decisionWorker, "missing", "Use a map", 4)
	for _, state := range []string{"merged", "cancelled"} {
		execState(t, f, "UPDATE ticket SET status=? WHERE id='T-1'", state)
		before := decisionSnapshot(t, f)
		if got := decide(t, f, decisionWorker, "T-1", "Other", 3); got.Result != "rejected:T-1 is "+state {
			t.Fatal(got)
		}
		if decisionSnapshot(t, f) != before {
			t.Fatal("terminal refusal changed state")
		}
	}

	for _, tc := range []struct {
		name, ticket, text string
		actor              Actor
		acknowledged       bool
	}{
		{"other ticket", "T-2", "Use a map", Actor{"dispatcher", "dispatcher"}, false},
		{"other text", "T-1", "Use a list", Actor{"dispatcher", "dispatcher"}, false},
		{"other author", "T-1", "Use a map", decisionWorker, false},
		{"acknowledged decision", "T-1", "Use a map", Actor{"dispatcher", "dispatcher"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := assignedFixture(t)
			author := Actor{"dispatcher", "dispatcher"}
			if got := decide(t, f, author, "T-1", "Use a map", 0); got.Result != "N-1" {
				t.Fatal(got)
			}
			before := decisionSnapshot(t, f)
			if got := decide(t, f, author, "T-1", "Use a map", 0); got.Result != "no-op" || decisionSnapshot(t, f) != before {
				t.Fatalf("identical open retry changed state: %+v", got)
			}
			if tc.acknowledged {
				ackDecision(t, f, decisionHuman, "N-1", 0)
			}
			if got := decide(t, f, tc.actor, tc.ticket, tc.text, 0); got.Result != "N-2" {
				t.Fatalf("distinct decision did not create an item: %+v", got)
			}
			wantState(t, f, "1", "SELECT count(*) FROM item WHERE id='N-2' AND kind='decision' AND state='open' AND ticket=? AND body=? AND created_by=?", tc.ticket, tc.text, tc.actor.Name)
			wantState(t, f, "2", "SELECT count(*) FROM item")
			before = decisionSnapshot(t, f)
			if got := decide(t, f, tc.actor, tc.ticket, tc.text, 0); got.Result != "no-op" || decisionSnapshot(t, f) != before {
				t.Fatalf("identical open retry changed state: %+v", got)
			}
		})
	}
}
func TestAckDecisions(t *testing.T) {
	f := decisionScheduler(t, assignedFixture(t))
	for i, kind := range []string{"decision", "question", "scheduler", "decision", "decision", "decision"} {
		addAnswerItem(t, f, fmt.Sprintf("N-%d", i+1), kind)
	}
	execState(t, f, "UPDATE item SET state='closed' WHERE id='N-5'")
	execState(t, f, "UPDATE item SET state='answered',answer='Overruled' WHERE id='N-6'")
	for _, actor := range []Actor{{"dispatcher", "dispatcher"}, decisionWorker, {"planner", "scheduler"}} {
		before := decisionSnapshot(t, f)
		ackDecision(t, f, actor, "all", 3)
		if decisionSnapshot(t, f) != before {
			t.Fatal("refused ack changed state")
		}
	}
	ackDecision(t, f, decisionHuman, "missing", 4)
	ackDecision(t, f, decisionHuman, "N-1", 0)
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE id='N-4' AND state='open' AND answer IS NULL AND answered_by IS NULL AND answered_at IS NULL AND answer_source IS NULL")
	wantState(t, f, "closed/human/terminal/2026-11-05T00:00:00Z/NULL", "SELECT state||'/'||answered_by||'/'||answered_at||'/'||COALESCE(answer,'NULL') FROM item WHERE id='N-1'")
	before := decisionSnapshot(t, f)
	if ackDecision(t, f, decisionHuman, "N-1", 0).Result != "no-op" {
		t.Fatal("repeat ack")
	}
	if got := ackDecision(t, f, decisionHuman, "N-2", 3); got.Result != "rejected:N-2 is not a decision or added notice" {
		t.Fatal(got)
	}
	if decisionSnapshot(t, f) != before {
		t.Fatal("ack retry/refusal changed state")
	}
	ackDecision(t, f, decisionHuman, "all", 0)
	wantState(t, f, "2", "SELECT count(*) FROM item WHERE state='open' AND kind IN ('question','scheduler')")
	wantState(t, f, "closed/human/terminal/NULL", "SELECT state||'/'||answered_by||'/'||COALESCE(answer,'NULL') FROM item WHERE id='N-4'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE id='N-5' AND state='closed' AND answered_by IS NULL")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE id='N-6' AND state='answered' AND answer='Overruled'")
	if ackDecision(t, f, decisionHuman, "all", 0).Result != "no-op" || ackDecision(t, f, decisionHuman, "N-6", 0).Result != "no-op" {
		t.Fatal("ack without open decisions")
	}
}
func TestOverruleReworksLiveTicket(t *testing.T) {
	for _, status := range []string{"done", "needs_user", "blocked", "assigned", "in_progress", "open"} {
		for _, closed := range []bool{false, true} {
			for _, scheduler := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/ack=%t/scheduler=%t", status, closed, scheduler), func(t *testing.T) {
					f := residentFactory(t)
					requestSet(t, f, 1, 1, "head", 0)
					if scheduler {
						f = decisionScheduler(t, f)
					}
					addAnswerItem(t, f, "N-1", "decision")
					if closed {
						ackDecision(t, f, decisionHuman, "N-1", 0)
					}
					clears := status == "done" || status == "needs_user" || status == "blocked"
					execState(t, f, "UPDATE ticket SET status=? WHERE id='T-1'", status)
					if status == "open" {
						execState(t, f, "UPDATE ticket SET owner=NULL WHERE id='T-1'")
					}
					if !clears {
						execState(t, f, "UPDATE ticket SET done_pr=NULL,done_ref=NULL,done_head_sha=NULL,done_spec_version=NULL,done_family=NULL WHERE id='T-1'")
					}
					execState(t, f, "DELETE FROM outbox")
					beforeRev := specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'")
					schedulerAt(t, 10)
					overrule(t, f, "N-1", "Use a list")
					expected := status
					if status == "done" {
						expected = "assigned"
					}
					wantState(t, f, expected, "SELECT status FROM ticket WHERE id='T-1'")
					wantState(t, f, "1", "SELECT count(*) FROM ticket WHERE id='T-1' AND done_pr IS NULL AND done_ref IS NULL AND done_head_sha IS NULL AND done_spec_version IS NULL AND done_family IS NULL")
					if clears && specValue(t, f.Store.DB, "SELECT rev FROM ticket WHERE id='T-1'") == beforeRev {
						t.Fatal("rework did not bump revision")
					}
					setState := "open"
					if clears {
						setState = "cancelled"
					}
					wantState(t, f, setState, "SELECT state FROM review_set")
					wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE state=?", map[bool]string{true: "cancelled", false: "queued"}[clears])
					wantState(t, f, "2026-11-05T00:00:10Z", "SELECT value FROM kv WHERE key='overruled:T-1'")
					wantState(t, f, "answered/Use a list/human/terminal/2026-11-05T00:00:10Z/human instruction", "SELECT state||'/'||answer||'/'||answered_by||'/'||answered_at||'/'||answer_source FROM item WHERE id='N-1'")
					count := 0
					if status != "open" {
						count++
						wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='N-1 overruled for T-1: Use a list' AND ticket='T-1'")
					}
					if clears {
						count++
						wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text='review round 1 of T-1 cancelled: RS-1'")
					}
					if scheduler {
						count++
						wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='planner' AND text='N-1 overruled for T-1: Use a list' AND ticket='T-1'")
					}
					wantState(t, f, fmt.Sprint(count), "SELECT count(*) FROM outbox")
					wantState(t, f, "0", "SELECT count(*) FROM taste")
				})
			}
		}
	}
}
func TestOverruleMergedOnlyRings(t *testing.T) {
	f := decisionScheduler(t, residentFactory(t))
	requestSet(t, f, 1, 1, "head", 0)
	addAnswerItem(t, f, "N-1", "decision")
	execState(t, f, "UPDATE ticket SET status='merged' WHERE id='T-1'")
	before, err := ReadTicket(f.Store.DB, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	execState(t, f, "DELETE FROM outbox")
	overrule(t, f, "N-1", "Use a list")
	after, err := ReadTicket(f.Store.DB, "T-1")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("merged ticket changed: %+v %+v %v", before, after, err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM kv WHERE key LIKE 'overruled:%'")
	wantState(t, f, "open", "SELECT state FROM review_set")
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE state='queued'")
	wantState(t, f, "2", "SELECT count(*) FROM outbox WHERE agent IN('worker-1','planner') AND ticket='T-1' AND text='N-1 overruled for T-1: Use a list'")
	wantState(t, f, "2", "SELECT count(*) FROM outbox")
}
func replaceDecisions(t *testing.T, f Factory, old, text string) {
	t.Helper()
	ticketWrite(t, f, "dispatcher", "ticket add", func(tx *store.Tx) (string, error) { return f.AddTickets(tx, []byte(text), old) }, 0)
}
func replacedDecisionFixture(t *testing.T) Factory {
	t.Helper()
	f := splitFixture(t)
	addAnswerItem(t, f, "N-1", "decision")
	replaceDecisions(t, f, "T-1", splitTickets)
	execState(t, f, "UPDATE agent SET stop_for=NULL")
	assignTicket(t, f, "T-2", "worker-1")
	assignTicket(t, f, "T-3", "worker-2")
	return f
}
func TestOverruleFollowsReplacement(t *testing.T) {
	for _, chain := range []bool{false, true} {
		t.Run(fmt.Sprint(chain), func(t *testing.T) {
			f := replacedDecisionFixture(t)
			wantState(t, f, "T-2,T-3", "SELECT value FROM kv WHERE key='replaced_by:T-1'")
			target := "T-2"
			if chain {
				replaceDecisions(t, f, "T-2", "[[ticket]]\nid='T-4'\nowns=['S-1']\n")
				execState(t, f, "UPDATE agent SET stop_for=NULL")
				assignTicket(t, f, "T-4", "worker-1")
				target = "T-4"
			}
			execState(t, f, "UPDATE ticket SET status='done',done_pr=17,done_ref='17',done_head_sha='head',done_spec_version=1,done_family='openai' WHERE id=?", target)
			execState(t, f, "DELETE FROM outbox")
			overrule(t, f, "N-1", "replaced by T-2,T-3")
			wantState(t, f, "assigned", "SELECT status FROM ticket WHERE id=?", target)
			wantState(t, f, "1", "SELECT count(*) FROM ticket WHERE id=? AND done_pr IS NULL AND done_ref IS NULL AND done_head_sha IS NULL AND done_spec_version IS NULL AND done_family IS NULL", target)
			for _, id := range []string{target, "T-3"} {
				wantState(t, f, "2026-11-05T00:00:00Z", "SELECT value FROM kv WHERE key=?", "overruled:"+id)
				wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE ticket=? AND text=?", id, "N-1 overruled for "+id+": replaced by T-2,T-3")
			}
			wantState(t, f, "2", "SELECT count(*) FROM outbox")
			wantState(t, f, "answered", "SELECT state FROM item WHERE id='N-1'")
		})
	}
	for _, successors := range []string{"missing", ""} {
		t.Run("cancelled/"+successors, func(t *testing.T) {
			f := completedFactory(t)
			addAnswerItem(t, f, "N-1", "decision")
			execState(t, f, "UPDATE ticket SET status='cancelled' WHERE id='T-1'")
			if successors == "" {
				execState(t, f, "INSERT INTO kv(key,value) VALUES('replaced_by:T-1','')")
			}
			before := decisionSnapshot(t, f)
			got := answerItem(t, f, decisionHuman, "N-1", "Use a list", "", "", 3)
			if got.Result != "rejected:T-1 is cancelled" || decisionSnapshot(t, f) != before {
				t.Fatalf("cancelled overrule: %+v", got)
			}
		})
	}
}
func TestOverrulePermissions(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprint(closed), func(t *testing.T) {
			f := assignedFixture(t)
			addAnswerItem(t, f, "N-1", "decision")
			if closed {
				ackDecision(t, f, decisionHuman, "N-1", 0)
			}
			for _, actor := range []Actor{{"dispatcher", "dispatcher"}, decisionWorker} {
				before := decisionSnapshot(t, f)
				answerItem(t, f, actor, "N-1", "Use a list", "", "docs", 3)
				if decisionSnapshot(t, f) != before {
					t.Fatal("refused overrule changed state")
				}
			}
			overrule(t, f, "N-1", "Use a list")
			before := decisionSnapshot(t, f)
			if got := overrule(t, f, "N-1", "Use a list"); got.Result != "no-op" {
				t.Fatal(got)
			}
			if got := answerItem(t, f, decisionHuman, "N-1", "Use a tree", "", "", 3); got.Result != "rejected:N-1 is already overruled" {
				t.Fatal(got)
			}
			if decisionSnapshot(t, f) != before {
				t.Fatal("repeat overrule changed state")
			}
		})
	}
}
func TestOverruleRollsBackAllTargets(t *testing.T) {
	f := replacedDecisionFixture(t)
	for _, family := range []string{"claude", "openai"} {
		f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: family + "-reviewer", Role: "reviewer", Family: family})
	}
	for i, id := range []string{"T-2", "T-3"} {
		execState(t, f, "UPDATE ticket SET status='done',done_pr=17,done_ref='17',done_head_sha='head',done_spec_version=1,done_family='openai' WHERE id=?", id)
		ticketWrite(t, f, "dispatcher", "review request", func(tx *store.Tx) (string, error) {
			return f.RequestReview(tx, Actor{"dispatcher", "dispatcher"}, ReviewRequestArgs{Ticket: id, Head: "head", Round: 1, PerFamily: 1})
		}, 0)
		wantState(t, f, "open", "SELECT state FROM review_set WHERE id=?", fmt.Sprintf("RS-%d", i+1))
	}
	execState(t, f, "CREATE TRIGGER fail_overrule BEFORE INSERT ON outbox WHEN NEW.ticket='T-3' AND NEW.text LIKE '%overruled for%' BEGIN SELECT RAISE(ABORT,'overrule delivery failure'); END")
	before := decisionSnapshot(t, f)
	logs := specValue(t, f.Store.DB, "SELECT count(*) FROM log")
	_, err := f.Store.Write(context.Background(), store.Request{Actor: decisionHuman.Name, Command: "answer"}, func(tx *store.Tx) (string, error) { return f.Answer(tx, decisionHuman, "N-1", "Use a list", "", "") })
	var dbErr interface{ Code() int }
	if !errors.As(err, &dbErr) || dbErr.Code() != 1811 || !strings.Contains(err.Error(), "overrule delivery failure") {
		t.Fatalf("expected trigger constraint: %v", err)
	}
	if decisionSnapshot(t, f) != before || specValue(t, f.Store.DB, "SELECT count(*) FROM log") != logs {
		t.Fatal("failed fanout committed partial state")
	}
}

func recoverDecision(t *testing.T, f Factory, head string) {
	t.Helper()
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "17", SHA: head}, 3)
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "17", SHA: head}, 0)
}
func TestReadyFailsAfterOverrule(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	runReady(t, f, 0)
	head := specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket WHERE id='T-1'")
	addAnswerItem(t, f, "N-1", "decision")
	schedulerAt(t, 10)
	overrule(t, f, "N-1", "Use a list")
	recoverDecision(t, f, head)
	check := func(code int) {
		t.Helper()
		out, _ := runReady(t, f, code)
		if code == 3 && !strings.Contains(out, "FAIL 4 review accepted: review predates an overrule") {
			t.Fatal(out)
		}
	}
	check(3)
	for round, second := range []int{10, 11} {
		schedulerAt(t, second)
		ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
			return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 1, 1, round+2, head, reviewText(""))
		}, 0)
		code := 3
		if second == 11 {
			code = 0
		}
		check(code)
	}
}
func TestNeedsYouReadyHidesOverruledGate(t *testing.T) {
	f := completedFactory(t)
	addAnswerItem(t, f, "N-1", "decision")
	gateRow(t, f, 17, "head", "pass", "2026-11-05T00:00:00Z")
	schedulerAt(t, 10)
	overrule(t, f, "N-1", "Use a list")
	recoverDecision(t, f, "head")
	check := func(count int) {
		t.Helper()
		n, err := f.NeedsYou(context.Background())
		if err != nil || len(n.Ready) != count || len(n.ReadyPRs) != count {
			t.Fatalf("ready=%+v err=%v", n, err)
		}
	}
	check(0)
	gateRow(t, f, 17, "head", "pass", "2026-11-05T00:00:10Z")
	check(0)
	gateRow(t, f, 17, "head", "pass", "2026-11-05T00:00:11Z")
	check(1)
}
func TestDecisionNeverBlocks(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	addAnswerItem(t, f, "N-1", "decision")
	runReady(t, f, 0)
	request(t, f, "needs-user", RequestArgs{Claim: 1, Question: "Which?"}, 0)
	id := specValue(t, f.Store.DB, "SELECT id FROM item WHERE kind='question'")
	answerItem(t, f, decisionHuman, id, "First", "", "", 0)
	wantState(t, f, "done", "SELECT status FROM ticket WHERE id='T-1'")
	wantState(t, f, "open", "SELECT state FROM item WHERE id='N-1'")
	runReady(t, f, 0)
	n, err := f.NeedsYou(context.Background())
	if err != nil || len(n.Ready) != 1 {
		t.Fatalf("decision blocked ready list: %+v %v", n, err)
	}
}
func TestNeedsYouDecisionsSection(t *testing.T) {
	f := completedFactory(t)
	addAnswerItem(t, f, "N-1", "decision")
	addAnswerItem(t, f, "N-2", "question")
	gateRow(t, f, 17, "head", "pass", "2026-11-05T00:00:00Z")
	var out bytes.Buffer
	if err := f.Read(context.Background(), decisionHuman, "needs-you", "", false, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	question := strings.Index(text, "N-2 question T-1")
	section := strings.Index(text, "Decisions (for your information):")
	decision := strings.Index(text, "N-1 T-1 by worker-1\nChoose a path")
	ready := strings.Index(text, "Ready to merge:")
	if question < 0 || section <= question || decision <= section || ready <= decision {
		t.Fatal(text)
	}
	if strings.Count(text, "N-1") != 1 || strings.Contains(text[:section], "N-1") {
		t.Fatalf("decision must appear once, under the decisions heading:\n%s", text)
	}
	out.Reset()
	if err := f.Read(context.Background(), decisionHuman, "needs-you", "", true, &out); err != nil {
		t.Fatal(err)
	}
	var n NeedsYou
	if err := json.Unmarshal(out.Bytes(), &n); err != nil {
		t.Fatal(err)
	}
	if len(n.Items) != 2 || n.Items[0].Kind != "decision" || n.Items[0].CreatedBy != "worker-1" || n.Items[1].Kind != "question" {
		t.Fatal(out.String())
	}
}
func TestDispatcherNotRungForDecisionItems(t *testing.T) {
	for _, question := range []bool{false, true} {
		t.Run(fmt.Sprint(question), func(t *testing.T) {
			f := assignedFixture(t)
			addAnswerItem(t, f, "N-1", "decision")
			if question {
				addAnswerItem(t, f, "N-2", "question")
			}
			execState(t, f, "DELETE FROM outbox")
			if err := f.passDispatcher(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantState(t, f, "2026-11-05T00:00:00Z", "SELECT seen_at FROM item WHERE id='N-1'")
			count := "0"
			if question {
				count = "1"
				wantState(t, f, "new: N-2; run jax needs-you", "SELECT text FROM outbox WHERE agent='dispatcher'")
			}
			wantState(t, f, count, "SELECT count(*) FROM outbox")
		})
	}
}
func TestWhoamiListsOverruledDecisions(t *testing.T) {
	f := remoteFactory(t)
	assignTicket(t, f, "T-1", "worker-1")
	body := strings.Repeat("é", 82) + "\nEnd"
	id := decide(t, f, decisionWorker, "T-1", body, 0).Result
	overrule(t, f, id, "Use a\nlist")
	closed := decide(t, f, decisionWorker, "T-1", "Acknowledged only", 0).Result
	ackDecision(t, f, decisionHuman, closed, 0)
	schedulerAt(t, 1)
	later := decide(t, f, decisionWorker, "T-1", "Later\ndecision", 0).Result
	overrule(t, f, later, "Later instruction")
	read := func(actor Actor) {
		t.Helper()
		var out bytes.Buffer
		if err := f.Read(context.Background(), actor, "whoami", "", false, &out); err != nil {
			t.Fatal(err)
		}
		text := out.String()
		line := "  " + id + " overruled: Use a list (decision: " + strings.Repeat("é", 80) + ")\n"
		first := strings.Index(text, line)
		second := strings.Index(text, "  "+later+" overruled: Later instruction (decision: Later decision)")
		if first < 0 || second <= first || strings.Contains(text, "Acknowledged only") {
			t.Fatal(text)
		}
	}
	read(decisionWorker)
	schedulerAssign(t, f, Actor{"dispatcher", "dispatcher"}, "T-1", "worker-2", true, 0)
	read(Actor{"worker-2", "worker"})
	replaceDecisions(t, f, "T-1", "[[ticket]]\nid='T-3'\nowns=['S-1']\n")
	replaceDecisions(t, f, "T-3", "[[ticket]]\nid='T-4'\nowns=['S-1']\n")
	execState(t, f, "UPDATE agent SET stop_for=NULL")
	assignTicket(t, f, "T-4", "worker-1")
	read(decisionWorker)
}
func TestVerdictTouchesSpec(t *testing.T) {
	finding := "[[finding]]\nseverity='P2'\nsummary='Use the approved behavior'\nevidence='The implementation changes S-1'\n"
	for _, tc := range []struct {
		text string
		code int
	}{
		{finding + "touches_spec=true\n", 0},
		{finding + "touches_spec=\"yes\"\n", 3},
		{"touches_spec=true\n" + finding, 3},
	} {
		t.Run(fmt.Sprint(tc.code)+tc.text, func(t *testing.T) {
			f := residentFactory(t)
			requestSet(t, f, 1, 1, "head", 0)
			assignReview(t, f, "RV-1", "claude-r1", 1)
			before := decisionSnapshot(t, f)
			got := postReview(t, f, "RV-1", "claude-r1", 1, tc.code, tc.text)
			if tc.code == 0 {
				wantState(t, f, tc.text, "SELECT verdict FROM review_request WHERE id='RV-1'")
			} else if !strings.HasPrefix(got.Result, "rejected:invalid verdict:") || decisionSnapshot(t, f) != before {
				t.Fatalf("invalid verdict: %+v", got)
			}
		})
	}
}
func TestReviewerVerdictExampleIsValid(t *testing.T) {
	data, err := roles.Files.ReadFile("reviewer.md")
	if err != nil {
		t.Fatal(err)
	}
	_, example, ok := strings.Cut(string(data), "```toml\n")
	if !ok {
		t.Fatal("missing TOML example")
	}
	example, _, ok = strings.Cut(example, "```")
	if !ok {
		t.Fatal("unclosed TOML example")
	}
	if err := validateVerdict([]byte(example)); err != nil {
		t.Fatal(err)
	}
}
func TestReadyGateRacesOverrule(t *testing.T) {
	f, _, _ := readyFixture(t, readyBinary(t))
	head := specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket WHERE id='T-1'")
	addAnswerItem(t, f, "N-1", "decision")
	dir := t.TempDir()
	entered := filepath.Join(dir, "entered")
	resume := filepath.Join(dir, "resume")
	script := `#!/bin/sh
case "$1" in
landed) printf '%s\n' "{\"state\":\"open\",\"head\":\"$TEST_HEAD\"}" ;;
checks)
 : > "$TEST_ENTERED"
 while [ ! -f "$TEST_RESUME" ]; do sleep 0.01; done
 printf '%s\n' '{"state":"green","detail":"checks passed"}' ;;
verdict) printf '%s\n' '{}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "jax-forge-paused"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.Config.Forge = "paused"
	f.Config.ForgeEnv = map[string]string{"TEST_HEAD": head, "TEST_ENTERED": entered, "TEST_RESUME": resume}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	type gateResult struct {
		code int
		err  error
		text string
	}
	finished := make(chan gateResult, 1)
	go func() {
		var out, stderr bytes.Buffer
		code, err := f.Ready(ctx, decisionWorker, "T-1", &out, &stderr)
		finished <- gateResult{code, err, out.String()}
	}()
	released := false
	release := func() {
		if !released {
			released = true
			if err := os.WriteFile(resume, nil, 0600); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { release(); cancel() }()
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case result := <-finished:
			t.Fatalf("gate ended before checks: %+v", result)
		case <-ctx.Done():
			t.Fatal("gate never entered checks")
		case <-time.After(10 * time.Millisecond):
		}
	}
	schedulerAt(t, 10)
	overrule(t, f, "N-1", "Use a list")
	recoverDecision(t, f, head)
	schedulerAt(t, 11)
	release()
	select {
	case got := <-finished:
		if got.err != nil || got.code != 3 || !strings.Contains(got.text, "ticket changed during the gate") {
			t.Fatalf("racing gate=%+v", got)
		}
	case <-ctx.Done():
		t.Fatal("gate did not resume")
	}
	wantState(t, f, "fail", "SELECT result FROM log WHERE kind='gate' ORDER BY id DESC LIMIT 1")
	wantState(t, f, "ticket changed during the gate", "SELECT json_extract(detail,'$.reason') FROM log WHERE kind='gate' ORDER BY id DESC LIMIT 1")
	n, err := f.NeedsYou(context.Background())
	if err != nil || len(n.Ready) != 0 {
		t.Fatalf("stale gate listed ready: %+v %v", n, err)
	}
}

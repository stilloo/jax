package core

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func TestEmptyNeedsYouJSON(t *testing.T) {
	s, _ := specFixture(t)
	n, err := (Factory{Store: s}).NeedsYou(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"items":[],"ready":[],"ready_prs":[],"org_changes":[]}` {
		t.Fatalf("empty needs-you = %s", data)
	}
}

func TestNeedsYouJSONFields(t *testing.T) {
	want := `{"items":[{"id":"N-1","kind":"question","ticket":"T-1","body":"Which?","spec_version":1,"urgent":true,"created_at":"2026-11-05T00:00:00Z","created_by":"worker-1"}],"ready":[{"ticket":"T-1","ref":"12","head":"abc","at":"2026-11-05T00:00:00Z"}],"ready_prs":[{"ticket":"T-1","ref":"12","head":"abc","at":"2026-11-05T00:00:00Z","pr":12}],"org_changes":[]}`
	var value NeedsYou
	if err := json.Unmarshal([]byte(want), &value); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("needs-you = %s; want %s", got, want)
	}
}

func gateRow(t *testing.T, f Factory, pr int, head, result, at string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"ref": fmt.Sprint(pr), "head": head})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES(?,'pass','ready','T-1',1,'gate',?,?)", at, result, string(data)); err != nil {
		t.Fatal(err)
	}
}
func TestReadyPRList(t *testing.T) {
	f := completedFactory(t)
	check := func(want bool, head, at string) {
		t.Helper()
		got, err := f.NeedsYou(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !want {
			if len(got.ReadyPRs) != 0 {
				t.Fatalf("unexpected ready PRs=%+v", got.ReadyPRs)
			}
			return
		}
		number := 17
		expected := []ReadyPR{{ReadyRef: ReadyRef{Ticket: "T-1", Ref: "17", Head: head, At: at}, PR: &number}}
		if !reflect.DeepEqual(got.ReadyPRs, expected) {
			t.Fatalf("ready PRs=%+v want %+v", got.ReadyPRs, expected)
		}
	}
	check(false, "", "")
	gateRow(t, f, 17, "wrong-head", "pass", "2026-11-06T00:00:00Z")
	check(false, "", "")
	gateRow(t, f, 17, "head", "pass", "2026-11-05T00:00:00Z")
	check(true, "head", "2026-11-05T00:00:00Z")
	gateRow(t, f, 18, "head", "fail", "2026-11-07T00:00:00Z")
	check(true, "head", "2026-11-05T00:00:00Z")
	if _, err := f.Store.DB.Exec(`INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('2026-11-05T00:00:00Z','pass','ready','T-1',1,'request','fail','{"pr":17,"head":"head"}')`); err != nil {
		t.Fatal(err)
	}
	check(true, "head", "2026-11-05T00:00:00Z")
	gateRow(t, f, 17, "head", "fail", "2026-11-04T00:00:00Z")
	check(false, "", "")
	gateRow(t, f, 17, "head", "pass", "2026-11-03T00:00:00Z")
	check(true, "head", "2026-11-03T00:00:00Z")
	request(t, f, "done", RequestArgs{Claim: 1, Ref: "17", SHA: "new-head"}, 0)
	check(false, "", "")
	gateRow(t, f, 17, "new-head", "pass", "2026-11-02T00:00:00Z")
	check(true, "new-head", "2026-11-02T00:00:00Z")
	request(t, f, "needs-user", RequestArgs{Claim: 1, Question: "One more thing?"}, 0)
	check(false, "", "")
	for _, status := range []string{"assigned", "merged", "cancelled"} {
		if _, err := f.Store.DB.Exec("UPDATE ticket SET status=? WHERE id='T-1'", status); err != nil {
			t.Fatal(err)
		}
		check(false, "", "")
	}
}
func TestNeedsYouOpenOrdering(t *testing.T) {
	f := assignedFixture(t)
	if _, err := f.Store.DB.Exec(`INSERT INTO item(id,kind,ticket,body,spec_version,urgent,state,created_at,created_by) VALUES
 ('N-1','question','T-1','old normal',1,0,'open','2026-11-04T00:00:00Z','worker-1'),
 ('N-2','blocked','T-1','new urgent',1,1,'open','2026-11-06T00:00:00Z','worker-1'),
 ('N-3','question',NULL,'old urgent',1,1,'open','2026-11-05T00:00:00Z','worker-1'),
 ('N-4','question','T-1','already answered',1,1,'answered','2026-11-03T00:00:00Z','worker-1')`); err != nil {
		t.Fatal(err)
	}
	before := domainSnapshot(t, f.Store)
	logs := specValue(t, f.Store.DB, "SELECT count(*) FROM log")
	got, err := f.NeedsYou(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"items":[{"id":"N-3","kind":"question","ticket":"","body":"old urgent","spec_version":1,"urgent":true,"created_at":"2026-11-05T00:00:00Z","created_by":"worker-1"},{"id":"N-2","kind":"blocked","ticket":"T-1","body":"new urgent","spec_version":1,"urgent":true,"created_at":"2026-11-06T00:00:00Z","created_by":"worker-1"},{"id":"N-1","kind":"question","ticket":"T-1","body":"old normal","spec_version":1,"urgent":false,"created_at":"2026-11-04T00:00:00Z","created_by":"worker-1"}],"ready":[],"ready_prs":[],"org_changes":[]}`
	if string(data) != want {
		t.Fatalf("needs-you JSON=%s want %s", data, want)
	}
	if domainSnapshot(t, f.Store) != before || specValue(t, f.Store.DB, "SELECT count(*) FROM log") != logs {
		t.Fatal("needs-you wrote state")
	}
}

func TestNeedsYouSameTimestampOrder(t *testing.T) {
	f := assignedFixture(t)
	for i := 1; i <= 11; i++ {
		addAnswerItem(t, f, fmt.Sprintf("N-%d", i), "question")
	}
	n, err := f.NeedsYou(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Items) != 11 {
		t.Fatalf("item count=%d", len(n.Items))
	}
	for i, item := range n.Items {
		if want := fmt.Sprintf("N-%d", i+1); item.ID != want {
			t.Fatalf("item %d=%s want %s", i, item.ID, want)
		}
	}
}

func TestReadyRefsAndClosedExclusion(t *testing.T) {
	f := completedFactory(t)
	for _, ref := range []string{"42", "feature-x", "0"} {
		request(t, f, "done", RequestArgs{Claim: 1, Ref: ref, SHA: "head"}, 0)
		detail, _ := json.Marshal(map[string]string{"ref": ref, "head": "head"})
		if _, err := f.Store.DB.Exec("INSERT INTO log(at,actor,command,ticket,claim,kind,result,detail) VALUES('now','human','ready','T-1',1,'gate','pass',?)", string(detail)); err != nil {
			t.Fatal(err)
		}
		n, err := f.NeedsYou(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		if len(n.Ready) != 1 || n.Ready[0].Ref != ref || len(n.ReadyPRs) != 1 || n.ReadyPRs[0].Ref != ref {
			t.Fatalf("%s", data)
		}
		if ref == "feature-x" {
			if n.ReadyPRs[0].PR != nil {
				t.Fatalf("branch has pr: %s", data)
			}
		} else if n.ReadyPRs[0].PR == nil || fmt.Sprint(*n.ReadyPRs[0].PR) != ref {
			t.Fatalf("numeric pr missing: %s", data)
		}
	}
	addAnswerItem(t, f, "N-1", "ref_closed")
	n, err := f.NeedsYou(context.Background())
	if err != nil || len(n.Ready) != 0 || len(n.ReadyPRs) != 0 {
		t.Fatalf("%+v %v", n, err)
	}
	if _, err := f.Store.DB.Exec("UPDATE item SET state='closed' WHERE id='N-1'"); err != nil {
		t.Fatal(err)
	}
	n, err = f.NeedsYou(context.Background())
	if err != nil || len(n.Ready) != 1 {
		t.Fatalf("%+v %v", n, err)
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET claim=2 WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	n, err = f.NeedsYou(context.Background())
	if err != nil || len(n.Ready) != 0 {
		t.Fatalf("previous claim gate leaked: %+v %v", n, err)
	}
}

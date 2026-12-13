package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func reviewText(findings string) []byte { return []byte("families=['openai']\n" + findings) }
func findingText(id, severity, state string) string {
	return fmt.Sprintf("[[finding]]\nid=%q\nseverity=%q\nstate=%q\nevidence='test evidence'\nreason='ruling'\n", id, severity, state)
}
func reviewRound(t *testing.T, f Factory, actor Actor, round int, data []byte, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, actor.Name, "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, actor, "T-1", 1, 1, round, "review-head", data)
	}, code)
}
func roundFindings(open int) string {
	var text string
	for i := 1; i <= 3; i++ {
		state := "fixed"
		if i <= open {
			state = "open"
		}
		text += findingText(fmt.Sprintf("F-%d", i), "medium", state)
	}
	return text
}

func TestReviewOpenFindingsDoorbell(t *testing.T) {
	for _, tc := range []struct {
		name, findings, verdict, text string
		unowned                       bool
	}{
		{
			name: "singular", findings: findingText("F-1", "medium", "open"), verdict: "continue",
			text: "review round 1 of T-1 found 1 open finding; run jax whoami",
		},
		{
			name: "all open severities", verdict: "continue",
			findings: findingText("F-1", "high", "open") + findingText("F-2", "medium", "open") + findingText("F-3", "low", "open") +
				findingText("F-4", "medium", "fixed") + findingText("F-5", "low", "waived"),
			text: "review round 1 of T-1 found 3 open findings; run jax whoami",
		},
		{name: "accepted", verdict: "accepted"},
		{name: "accepted with low finding", findings: findingText("F-1", "low", "open"), verdict: "accepted"},
		{name: "unowned", findings: findingText("F-1", "medium", "open"), verdict: "continue", unowned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := completedFactory(t)
			if tc.unowned {
				execState(t, f, "UPDATE ticket SET owner=NULL WHERE id='T-1'")
			}
			var lastID int
			if err := f.Store.DB.QueryRow("SELECT COALESCE(MAX(id),0) FROM outbox").Scan(&lastID); err != nil {
				t.Fatal(err)
			}
			data := reviewText(tc.findings)
			actor := Actor{"dispatcher", "dispatcher"}
			if got := reviewRound(t, f, actor, 1, data, 0).Result; !strings.HasPrefix(got, tc.verdict) {
				t.Fatalf("verdict=%s want %s", got, tc.verdict)
			}
			wantCount := "0"
			if tc.text != "" {
				wantCount = "1"
				wantState(t, f, "worker-1/"+tc.text+"/T-1", "SELECT agent||'/'||text||'/'||ticket FROM outbox WHERE id>?", lastID)
				wantState(t, f, "1", "SELECT needs_worktree IS NULL FROM outbox WHERE id>?", lastID)
			}
			wantState(t, f, wantCount, "SELECT count(*) FROM outbox WHERE id>?", lastID)
			if got := reviewRound(t, f, actor, 1, data, 0).Result; got != "no-op" {
				t.Fatalf("replay=%s", got)
			}
			wantState(t, f, wantCount, "SELECT count(*) FROM outbox WHERE id>?", lastID)
			if tc.verdict == "continue" {
				fixed := reviewText(strings.ReplaceAll(tc.findings, "state=\"open\"", "state=\"fixed\""))
				if got := reviewRound(t, f, actor, 2, fixed, 0).Result; got != "accepted" {
					t.Fatalf("fixed verdict=%s", got)
				}
				wantState(t, f, wantCount, "SELECT count(*) FROM outbox WHERE id>?", lastID)
			}
		})
	}
}

func TestWhoamiOpenReviewFindings(t *testing.T) {
	f := completedFactory(t)
	assignTicket(t, f, "T-2", "worker-2")
	whoami := func(worker string) string {
		t.Helper()
		var out bytes.Buffer
		if err := f.Read(context.Background(), Actor{worker, "worker"}, "whoami", "", false, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	assertAbsent := func(out string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			if strings.Contains(out, text) {
				t.Errorf("whoami contains %q:\n%s", text, out)
			}
		}
	}
	assertAbsent(whoami("worker-1"), "severity=", "evidence=")
	evidence := "The write drops the final entry.\nReproduce with two entries.\n" + strings.Repeat("Keep the complete evidence. ", 100)
	findings := strings.Replace(findingText("F-1", "high", "open"), "evidence='test evidence'", "evidence='''"+evidence+"'''", 1) +
		findingText("F-2", "medium", "open") + findingText("F-3", "low", "open") +
		findingText("F-4", "medium", "fixed") + findingText("F-5", "low", "waived")
	actor := Actor{"dispatcher", "dispatcher"}
	reviewRound(t, f, actor, 1, reviewText(findings), 0)
	out := whoami("worker-1")
	for _, line := range []string{
		"  F-1 severity=high evidence=" + evidence + "\n",
		"  F-2 severity=medium evidence=test evidence\n",
		"  F-3 severity=low evidence=test evidence\n",
	} {
		if strings.Count(out, line) != 1 || strings.Index(out, line) < strings.Index(out, "T-1 claim=1") {
			t.Errorf("whoami missing finding beneath claim %q:\n%s", line, out)
		}
	}
	assertAbsent(out, "F-4", "F-5", "T-2 claim=")
	other := whoami("worker-2")
	if !strings.Contains(other, "T-2 claim=1") {
		t.Fatalf("other worker missing its claim:\n%s", other)
	}
	assertAbsent(other, "F-1", "F-2", "F-3", evidence, "T-1 claim=")

	findings = findingText("F-1", "high", "fixed") + findingText("F-2", "medium", "open") + findingText("F-3", "low", "open")
	reviewRound(t, f, actor, 2, reviewText(findings), 0)
	out = whoami("worker-1")
	assertAbsent(out, "F-1", evidence)
	if !strings.Contains(out, "F-2 severity=medium evidence=test evidence") || !strings.Contains(out, "F-3 severity=low evidence=test evidence") {
		t.Fatalf("whoami missing latest open findings:\n%s", out)
	}
	execState(t, f, "UPDATE ticket SET claim=2 WHERE id='T-1'")
	assertAbsent(whoami("worker-1"), "F-1", "F-2", "F-3")
	execState(t, f, "UPDATE ticket SET claim=1 WHERE id='T-1'")
	findings = strings.ReplaceAll(findings, "severity=\"medium\"\nstate=\"open\"", "severity=\"medium\"\nstate=\"fixed\"")
	if got := reviewRound(t, f, actor, 3, reviewText(findings), 0).Result; got != "accepted" {
		t.Fatalf("verdict=%s", got)
	}
	assertAbsent(whoami("worker-1"), "F-1", "F-2", "F-3", "severity=", "evidence=")
}

func TestReviewVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		counts []int
		want   string
	}{
		{"zero", []int{0}, "accepted"}, {"zero twice", []int{0, 0}, "accepted"}, {"decreasing to zero", []int{2, 1, 0}, "accepted"},
		{"flat three", []int{3, 3, 3}, "stalled"}, {"decrease then flat", []int{3, 2, 2}, "continue"}, {"late decrease", []int{3, 3, 2}, "continue"}, {"flat twice", []int{1, 1}, "continue"},
		{"zero three times", []int{0, 0, 0}, "accepted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := completedFactory(t)
			for i, u := range tc.counts {
				result := reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, i+1, reviewText(roundFindings(u)), 0)
				if i == len(tc.counts)-1 && !strings.HasPrefix(result.Result, tc.want) {
					t.Fatalf("verdict=%s want %s", result.Result, tc.want)
				}
				if strings.HasPrefix(result.Result, "continue") && !strings.Contains(result.Result, fmt.Sprintf("round %d of backstop 8", i+1)) {
					t.Fatalf("missing backstop: %s", result.Result)
				}
				if got := specValue(t, f.Store.DB, "SELECT unresolved FROM review_round WHERE ticket='T-1' AND round=?", i+1); got != fmt.Sprint(u) {
					t.Fatalf("unresolved=%s", got)
				}
			}
			if tc.want == "stalled" {
				reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, len(tc.counts)+1, reviewText(roundFindings(3)), 3)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		rounds []string
		want   string
	}{
		{"recurs", []string{findingText("F-1", "medium", "fixed") + findingText("F-2", "medium", "open") + findingText("F-3", "medium", "open"), findingText("F-1", "medium", "open") + findingText("F-2", "medium", "fixed") + findingText("F-3", "medium", "fixed")}, "stalled"},
		{"omitted", []string{findingText("F-1", "medium", "open") + findingText("F-2", "medium", "open"), findingText("F-2", "medium", "fixed")}, "rejected"},
		{"severity", []string{findingText("F-1", "medium", "open"), findingText("F-1", "low", "open")}, "rejected"},
		{"new high", []string{"", "", findingText("F-1", "high", "open")}, "stalled"},
		{"new high after decrease", []string{findingText("F-1", "medium", "open") + findingText("F-2", "medium", "open"), findingText("F-1", "medium", "fixed") + findingText("F-2", "medium", "open"), findingText("F-2", "medium", "fixed") + findingText("F-3", "high", "open")}, "stalled"},
		{"accepted before recurrence", []string{findingText("F-1", "low", "fixed") + findingText("F-2", "medium", "open"), findingText("F-1", "low", "open") + findingText("F-2", "medium", "fixed")}, "accepted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := completedFactory(t)
			for i, text := range tc.rounds {
				code := 0
				if i == len(tc.rounds)-1 && tc.want == "rejected" {
					code = 3
				}
				result := reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, i+1, reviewText(text), code)
				if i == len(tc.rounds)-1 && !strings.HasPrefix(result.Result, tc.want) {
					t.Fatalf("verdict=%s want %s", result.Result, tc.want)
				}
			}
		})
	}
}
func TestReviewInputChecks(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"families", "families=[]\n"}, {"syntax", "families=["}, {"severity", string(reviewText(findingText("F-1", "critical", "open")))},
		{"state", string(reviewText(findingText("F-1", "low", "closed")))},
		{"evidence", strings.Replace(string(reviewText(findingText("F-1", "low", "fixed"))), "test evidence", "", 1)},
		{"reason", strings.Replace(string(reviewText(findingText("F-1", "low", "waived"))), "ruling", "", 1)},
		{"duplicate", string(reviewText(findingText("F-1", "low", "open") + findingText("F-1", "low", "open")))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := completedFactory(t)
			before := domainSnapshot(t, f.Store)
			reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, []byte(tc.text), 3)
			if domainSnapshot(t, f.Store) != before || specValue(t, f.Store.DB, "SELECT count(*) FROM finding") != "0" || specValue(t, f.Store.DB, "SELECT count(*) FROM review_round") != "0" {
				t.Fatal("bad input changed state")
			}
		})
	}
	for _, tc := range []struct {
		name, sql             string
		claim, version, round int
	}{
		{"not done", "UPDATE ticket SET status='assigned' WHERE id='T-1'", 1, 1, 1},
		{"old claim", "SELECT 1", 2, 1, 1}, {"skipped round", "SELECT 1", 1, 1, 2},
		{"amended", `INSERT INTO spec SELECT 2,text,basis_commit,'["T-1"]',reserved,created_at,actor FROM spec WHERE version=1`, 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := completedFactory(t)
			if _, err := f.Store.DB.Exec(tc.sql); err != nil {
				t.Fatal(err)
			}
			ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
				return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", tc.claim, tc.version, tc.round, "head", reviewText(""))
			}, 3)
		})
	}
}
func TestReviewPermissions(t *testing.T) {
	for _, severity := range []string{"low", "medium", "high"} {
		for _, touches := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", severity, touches), func(t *testing.T) {
				text := reviewText(findingText("F-1", severity, "waived") + fmt.Sprintf("touches_spec=%t\n", touches))
				f := completedFactory(t)
				code := 0
				if severity == "high" || touches {
					code = 3
				}
				reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, text, code)
				f = completedFactory(t)
				reviewRound(t, f, Actor{"human/terminal", "human"}, 1, text, 0)
				want := "1"
				if severity == "high" || touches {
					want = "0"
				}
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='violation' AND command='review'"); got != want {
					t.Fatalf("human waiver violation=%s want %s", got, want)
				}
			})
		}
	}
	f := completedFactory(t)
	reviewRound(t, f, Actor{"worker-1", "worker"}, 1, reviewText(""), 3)
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, reviewText(findingText("F-1", "medium", "open")), 0)
	changed := reviewText(findingText("F-1", "low", "fixed") + "touches_spec=true\n")
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 2, changed, 3)
	reviewRound(t, f, Actor{"human/terminal", "human"}, 2, changed, 0)
	for _, detail := range []string{"F-1 severity medium→low", "F-1 touches_spec false→true"} {
		if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='review' AND result='applied' AND detail=?", detail); got != "1" {
			t.Fatalf("change log %q=%s", detail, got)
		}
	}
}
func TestReviewStallEffects(t *testing.T) {
	for _, where := range []string{"fresh", "T-1", "T-2", "unconsumed-T-1", "lost-ticket"} {
		t.Run(where, func(t *testing.T) {
			f := workingFixture(t)
			if _, err := f.Store.DB.Exec("UPDATE agent SET last_hook_cwd=? WHERE name='worker-1'", f.Worktree("T-1", 1)); err != nil {
				t.Fatal(err)
			}
			if where != "fresh" {
				target := "T-2"
				if where == "T-1" {
					target = "T-1"
				}
				agentLog(t, f, "worker-1", "delivered", "applied", target, "{}")
				agentLog(t, f, "worker-1", "hook", "prompt", "", "{}")
				if where == "unconsumed-T-1" {
					agentLog(t, f, "worker-1", "delivered", "applied", "T-1", "{}")
				}
				if where == "lost-ticket" {
					if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-2' WHERE id='T-2'"); err != nil {
						t.Fatal(err)
					}
				}
			}
			for round := 1; round <= 3; round++ {
				result := reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, round, reviewText(roundFindings(3)), 0)
				if round == 3 && (result.Result != "stalled" || len(result.Effects) != 1) {
					t.Fatalf("stall=%+v", result)
				}
			}
			if got := specValue(t, f.Store.DB, "SELECT status||'/'||COALESCE(done_pr,'NULL')||'/'||COALESCE(done_head_sha,'NULL')||'/'||COALESCE(done_spec_version,'NULL')||'/'||COALESCE(done_family,'NULL') FROM ticket WHERE id='T-1'"); got != "blocked/17/head/1/claude" {
				t.Fatalf("stalled ticket=%s", got)
			}
			if got := specValue(t, f.Store.DB, "SELECT body FROM item WHERE kind='stalled'"); got != "review of T-1 stalled at round 3" {
				t.Fatalf("stall item=%s", got)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text='review of T-1 stalled; stop work on T-1' AND ticket IS NULL"); got != "1" {
				t.Fatalf("stall outbox=%s", got)
			}
			want := "NULL"
			if where == "fresh" || where == "T-1" {
				want = "T-1/c1:stall"
			}
			if got := specValue(t, f.Store.DB, "SELECT COALESCE(stop_for,'NULL') FROM agent WHERE name='worker-1'"); got != want {
				t.Fatalf("stop_for=%s want %s", got, want)
			}
		})
	}
}
func TestReviewNoOpAndMint(t *testing.T) {
	f := completedFactory(t)
	text := reviewText("[[finding]]\nseverity='low'\nstate='open'\n")
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, text, 0)
	if got := specValue(t, f.Store.DB, "SELECT finding FROM finding"); got != "F-1" {
		t.Fatalf("mint=%s", got)
	}
	rows := specValue(t, f.Store.DB, "SELECT count(*) FROM review_round")
	findings := specValue(t, f.Store.DB, "SELECT count(*) FROM finding")
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='blocked' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	before := domainSnapshot(t, f.Store)
	result := reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, text, 0)
	if result.Result != "no-op" || len(result.Effects) != 0 || domainSnapshot(t, f.Store) != before || specValue(t, f.Store.DB, "SELECT count(*) FROM review_round") != rows || specValue(t, f.Store.DB, "SELECT count(*) FROM finding") != findings {
		t.Fatalf("repeat=%+v", result)
	}
	assignTicket(t, f, "T-1", "worker-2")
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, text, 3)
}
func TestReviewClaimHistory(t *testing.T) {
	f := completedFactory(t)
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, reviewText(findingText("F-9", "medium", "fixed")), 0)
	assignTicket(t, f, "T-1", "worker-2")
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='done',done_pr=18,done_head_sha='new',done_spec_version=1,done_family='claude' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	text := reviewText(findingText("F-9", "medium", "open") + "[[finding]]\nseverity='low'\nstate='open'\n")
	result := ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 2, 1, 1, "head", text)
	}, 0)
	if !strings.HasPrefix(result.Result, "continue") {
		t.Fatalf("old-claim fixed finding recurred=%s", result.Result)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM finding WHERE finding='F-10' AND claim=2"); got != "1" {
		t.Fatalf("mint across claims=%s", got)
	}
	changed := reviewText(findingText("F-9", "low", "fixed") + findingText("F-10", "low", "fixed"))
	ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 2, 1, 2, "head", changed)
	}, 3)
}
func TestReviewRollback(t *testing.T) {
	f := completedFactory(t)
	if _, err := f.Store.DB.Exec("CREATE TRIGGER stop_review BEFORE INSERT ON finding WHEN NEW.finding='F-2' BEGIN SELECT RAISE(ABORT,'finding failure'); END"); err != nil {
		t.Fatal(err)
	}
	_, err := f.Store.Write(context.Background(), store.Request{Actor: "dispatcher", Command: "review"}, func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 1, 1, 1, "head", reviewText(findingText("F-1", "medium", "open")+findingText("F-2", "low", "open")))
	})
	var dbErr interface{ Code() int }
	if !errors.As(err, &dbErr) || dbErr.Code() != 1811 {
		t.Fatalf("expected trigger constraint: %v", err)
	}
	if specValue(t, f.Store.DB, "SELECT count(*) FROM review_round") != "0" || specValue(t, f.Store.DB, "SELECT count(*) FROM finding") != "0" {
		t.Fatal("partial review committed")
	}
}

func TestReviewLatestAttributesAcrossClaims(t *testing.T) {
	f := completedFactory(t)
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, reviewText(findingText("F-1", "medium", "fixed")), 0)
	assignTicket(t, f, "T-1", "worker-2")
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='done',done_pr=18,done_head_sha='next',done_spec_version=1,done_family='claude' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	changed := reviewText(findingText("F-1", "low", "open") + "touches_spec=true\n")
	ticketWrite(t, f, "human/terminal", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"human/terminal", "human"}, "T-1", 2, 1, 1, "head", changed)
	}, 0)
	kept := reviewText(findingText("F-1", "low", "fixed") + "touches_spec=true\n")
	ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 2, 1, 2, "head", kept)
	}, 0)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='review'"); got != "2" {
		t.Fatalf("carried attributes logged again=%s", got)
	}
	result := ticketWrite(t, f, "human/terminal", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"human/terminal", "human"}, "T-1", 2, 1, 1, "head", changed)
	}, 0)
	if result.Result != "no-op" || specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='review'") != "2" {
		t.Fatal("human retry repeated attribute changes")
	}
	restored := reviewText(findingText("F-1", "medium", "fixed"))
	ticketWrite(t, f, "human/terminal", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"human/terminal", "human"}, "T-1", 2, 1, 3, "head", restored)
	}, 0)
	ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 2, 1, 4, "head", restored)
	}, 0)
	for _, detail := range []string{"F-1 severity medium→low", "F-1 touches_spec false→true", "F-1 severity low→medium", "F-1 touches_spec true→false"} {
		if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='review' AND detail=?", detail); got != "1" {
			t.Fatalf("latest change %q logged %s times", detail, got)
		}
	}
}
func TestReviewNewHighClaimScope(t *testing.T) {
	f := completedFactory(t)
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, reviewText(findingText("F-9", "high", "open")), 0)
	assignTicket(t, f, "T-1", "worker-2")
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='done',done_pr=18,done_head_sha='next',done_spec_version=1,done_family='claude' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	rounds := []string{findingText("F-1", "medium", "open") + findingText("F-2", "medium", "open"), findingText("F-1", "medium", "fixed") + findingText("F-2", "medium", "open"), findingText("F-2", "medium", "fixed") + findingText("F-9", "high", "open")}
	for i, text := range rounds {
		result := ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
			return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 2, 1, i+1, "head", reviewText(text))
		}, 0)
		if i == 2 && result.Result != "stalled" {
			t.Fatalf("new high in current claim=%s", result.Result)
		}
	}
}
func TestReviewTouchesSpecPermission(t *testing.T) {
	f := completedFactory(t)
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, reviewText(findingText("F-1", "medium", "open")), 0)
	changed := reviewText(findingText("F-1", "medium", "open") + "touches_spec=true\n")
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 2, changed, 3)
}

func TestReviewUnknownKeys(t *testing.T) {
	f := completedFactory(t)
	text := strings.Replace(string(reviewText(findingText("F-1", "low", "open"))), "[[finding]]", "[[findings]]", 1)
	result := reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, []byte(text), 3)
	if !strings.Contains(result.Result, "findings") {
		t.Fatalf("unknown keys not named: %s", result.Result)
	}
	if specValue(t, f.Store.DB, "SELECT count(*) FROM review_round") != "0" {
		t.Fatal("typo accepted an empty review")
	}
}
func TestReviewFutureSpecVersion(t *testing.T) {
	f := completedFactory(t)
	result := ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 1, 2, 1, "head", reviewText(""))
	}, 3)
	if !strings.Contains(result.Result, "current") {
		t.Fatalf("future version rejection=%s", result.Result)
	}
}
func TestReviewNewHighDisposition(t *testing.T) {
	for _, state := range []string{"fixed", "waived"} {
		for _, blocking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", state, blocking), func(t *testing.T) {
				f := completedFactory(t)
				reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, reviewText(roundFindings(3)), 0)
				reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 2, reviewText(findingText("F-1", "medium", "fixed")+findingText("F-2", "medium", "open")+findingText("F-3", "medium", "open")), 0)
				remaining := "fixed"
				if blocking {
					remaining = "open"
				}
				text := reviewText(findingText("F-2", "medium", "fixed") + findingText("F-3", "medium", remaining) + findingText("F-4", "high", state))
				actor := Actor{"dispatcher", "dispatcher"}
				if state == "waived" {
					actor = Actor{"human/terminal", "human"}
				}
				result := reviewRound(t, f, actor, 3, text, 0)
				want := "accepted"
				if blocking {
					want = "stalled"
				}
				if result.Result != want {
					t.Fatalf("new high %s verdict=%s want %s", state, result.Result, want)
				}
			})
		}
	}
}
func TestReviewStallGuardBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rounds []string
		humans map[int]bool
		want   string
	}{
		{"prior open high", []string{
			findingText("F-1", "high", "open") + findingText("F-2", "medium", "open") + findingText("F-3", "medium", "open"),
			findingText("F-1", "high", "open") + findingText("F-2", "medium", "fixed") + findingText("F-3", "medium", "open"),
			findingText("F-1", "high", "fixed") + findingText("F-3", "medium", "fixed") + findingText("F-4", "high", "open"),
		}, nil, "continue"},
		{"prior waived high", []string{
			findingText("F-9", "high", "waived") + roundFindings(3),
			findingText("F-9", "high", "waived") + findingText("F-1", "medium", "fixed") + findingText("F-2", "medium", "open") + findingText("F-3", "medium", "open"),
			findingText("F-2", "medium", "fixed") + findingText("F-3", "medium", "fixed") + findingText("F-4", "high", "open"),
		}, map[int]bool{1: true, 2: true}, "stalled"},
		{"known high reopens", []string{
			findingText("F-1", "high", "waived") + findingText("F-2", "medium", "open") + findingText("F-3", "medium", "open") + findingText("F-4", "medium", "open"),
			findingText("F-2", "medium", "fixed") + findingText("F-3", "medium", "open") + findingText("F-4", "medium", "open"),
			findingText("F-1", "high", "open") + findingText("F-3", "medium", "fixed") + findingText("F-4", "medium", "fixed"),
		}, map[int]bool{1: true}, "continue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := completedFactory(t)
			for i, text := range tc.rounds {
				actor := Actor{"dispatcher", "dispatcher"}
				if tc.humans[i+1] {
					actor = Actor{"human/terminal", "human"}
				}
				result := reviewRound(t, f, actor, i+1, reviewText(text), 0)
				if i == 2 && !strings.HasPrefix(result.Result, tc.want) {
					t.Fatalf("verdict=%s want %s", result.Result, tc.want)
				}
			}
		})
	}
}
func TestReviewChangedRoundRejected(t *testing.T) {
	f := completedFactory(t)
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, reviewText(findingText("F-1", "low", "open")), 0)
	result := reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, reviewText(findingText("F-1", "low", "fixed")), 3)
	if result.Result != "rejected:review round is not next" {
		t.Fatalf("changed round rejection=%s", result.Result)
	}
	if specValue(t, f.Store.DB, "SELECT count(*) FROM review_round") != "1" || specValue(t, f.Store.DB, "SELECT state FROM finding") != "open" {
		t.Fatal("changed round rewrote history")
	}
}
func TestReviewMintReservesExplicitIDs(t *testing.T) {
	f := completedFactory(t)
	text := reviewText("[[finding]]\nseverity='low'\nstate='open'\n" + findingText("F-1", "low", "open"))
	reviewRound(t, f, Actor{"dispatcher", "dispatcher"}, 1, text, 0)
	if got := specValue(t, f.Store.DB, "SELECT finding FROM finding ORDER BY rowid LIMIT 1"); got != "F-2" {
		t.Fatalf("minted id=%s", got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM finding WHERE finding='F-1'"); got != "1" {
		t.Fatalf("explicit id overwritten=%s", got)
	}
}

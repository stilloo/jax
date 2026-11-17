package core

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func residentFactory(t *testing.T) Factory {
	t.Helper()
	f := completedFactory(t)
	for _, family := range []string{"claude", "openai"} {
		for i := 1; i <= 2; i++ {
			f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: fmt.Sprintf("%s-r%d", family, i), Role: "reviewer", Family: family})
		}
	}
	return f
}
func requestSet(t *testing.T, f Factory, round, k int, head string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, "dispatcher", "review request", func(tx *store.Tx) (string, error) {
		return f.RequestReview(tx, Actor{"dispatcher", "dispatcher"}, ReviewRequestArgs{Ticket: "T-1", Head: head, Round: round, PerFamily: k, Lenses: []string{"seams", "stress"}})
	}, code)
}
func assignReview(t *testing.T, f Factory, id, reviewer string, claim int) {
	t.Helper()
	if _, err := f.Store.DB.Exec("UPDATE review_request SET state='assigned',reviewer=?,review_claim=?,assigned_at='now' WHERE id=?", reviewer, claim, id); err != nil {
		t.Fatal(err)
	}
	ticketWrite(t, f, "pass", "assign review", func(tx *store.Tx) (string, error) {
		return "", tx.Outbox(reviewer, fmt.Sprintf("review %s claim %d assigned; run jax whoami", id, claim), "", "")
	}, 0)
}
func postReview(t *testing.T, f Factory, id, reviewer string, claim, code int, data string) store.Result {
	t.Helper()
	return ticketWrite(t, f, reviewer, "review post", func(tx *store.Tx) (string, error) {
		return f.PostReview(tx, Actor{reviewer, "reviewer"}, id, claim, []byte(data))
	}, code)
}
func waiveReview(t *testing.T, f Factory, id, family string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, "human/terminal", "review waive", func(tx *store.Tx) (string, error) {
		return f.WaiveReview(tx, Actor{"human/terminal", "human"}, id, family, "unavailable")
	}, code)
}
func recordSet(t *testing.T, f Factory, round int, text string, code int) store.Result {
	t.Helper()
	return ticketWrite(t, f, "dispatcher", "review", func(tx *store.Tx) (string, error) {
		return f.Review(tx, Actor{"dispatcher", "dispatcher"}, "T-1", 1, 1, round, "head", []byte(text))
	}, code)
}
func TestReviewSetFanoutReplayAndConflict(t *testing.T) {
	f := residentFactory(t)
	result := requestSet(t, f, 1, 2, "head", 0)
	if result.Result != "RS-1 RV-1 RV-2 RV-3 RV-4" {
		t.Fatal(result)
	}
	if got := specValue(t, f.Store.DB, "SELECT group_concat(family||'/'||lens,',') FROM review_request ORDER BY rowid"); got != "claude/seams,claude/stress,openai/seams,openai/stress" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT idea||'/'||claim||'/'||spec_version||'/'||base_sha FROM review_set"); !strings.HasPrefix(got, "v1/1/1/") {
		t.Fatal(got)
	}
	if requestSet(t, f, 1, 2, "head", 0).Result != result.Result {
		t.Fatal("replay changed ids")
	}
	if !strings.Contains(requestSet(t, f, 1, 1, "head", 3).Result, "already requested as RS-1") {
		t.Fatal("missing conflict")
	}
	requestSet(t, f, 2, 1, "other-head", 3)
	ticketWrite(t, f, "human/terminal", "cancel", func(tx *store.Tx) (string, error) {
		return f.CancelReview(tx, Actor{"human/terminal", "human"}, "RS-1")
	}, 0)
	if requestSet(t, f, 1, 1, "head", 0).Result != "RS-2 RV-5 RV-6" {
		t.Fatal("cancelled round not recreated")
	}
	ticketWrite(t, f, "human/terminal", "slug", func(tx *store.Tx) (string, error) { return "", setKV(tx, "spec_slug:v1", "idea") }, 0)
	requestSet(t, f, 2, 1, "head", 0)
	if got := specValue(t, f.Store.DB, "SELECT idea FROM review_set WHERE id='RS-3'"); got != "idea" {
		t.Fatal(got)
	}
}
func TestReviewSetLensesRepeatWithinEachFamily(t *testing.T) {
	f := residentFactory(t)
	ticketWrite(t, f, "dispatcher", "review request", func(tx *store.Tx) (string, error) {
		return f.RequestReview(tx, Actor{"dispatcher", "dispatcher"}, ReviewRequestArgs{Ticket: "T-1", Head: "head", Round: 1, PerFamily: 2, Lenses: []string{"security"}})
	}, 0)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM review_request WHERE lens='security'"); got != "4" {
		t.Fatal(got)
	}
}
func TestReviewPostCurrentClaimAndFormat(t *testing.T) {
	f := residentFactory(t)
	requestSet(t, f, 1, 1, "head", 0)
	postReview(t, f, "RV-1", "claude-r1", 1, 3, "none=true")
	assignReview(t, f, "RV-1", "claude-r1", 2)
	for _, tc := range []struct {
		reviewer string
		claim    int
	}{{"claude-r2", 2}, {"claude-r1", 1}, {"claude-r1", 3}} {
		if got := postReview(t, f, "RV-1", tc.reviewer, tc.claim, 3, "none=true").Result; got != "rejected:not the current claim of RV-1" {
			t.Fatal(got)
		}
	}
	for _, data := range []string{"", "none=false", "none=true\nfinding=[]", "none=true\nextra=true", "none=true\n[[finding]]\nseverity='P0'", "[[finding]]\nseverity='high'\nsummary='x'\nevidence='y'", "[[finding]]\nseverity='P2'\nsummary=''\nevidence='y'", "[[finding]]\nseverity='P1'\nsummary='x'", "none=["} {
		if !strings.HasPrefix(postReview(t, f, "RV-1", "claude-r1", 2, 3, data).Result, "rejected:invalid verdict:") {
			t.Fatal(data)
		}
	}
	text := "[[finding]]\nseverity='P0'\nsummary='bug'\nevidence='repro'\nwhere='code'\nfix='repair'\n"
	postReview(t, f, "RV-1", "claude-r1", 2, 0, text)
	if got := specValue(t, f.Store.DB, "SELECT verdict FROM review_request WHERE id='RV-1'"); got != text {
		t.Fatal(got)
	}
	postReview(t, f, "RV-1", "claude-r1", 2, 3, text)
	assignReview(t, f, "RV-2", "openai-r1", 1)
	if _, err := f.Store.DB.Exec("UPDATE review_set SET state='complete' WHERE id='RS-1'"); err != nil {
		t.Fatal(err)
	}
	postReview(t, f, "RV-2", "openai-r1", 1, 3, "none=true")
}
func TestReviewCompletionWaiverAndRecord(t *testing.T) {
	f := residentFactory(t)
	requestSet(t, f, 1, 2, "head", 0)
	assignReview(t, f, "RV-1", "claude-r1", 1)
	postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
	waiveReview(t, f, "RS-1", "openai", 0)
	if got := recordSet(t, f, 1, "families=['claude']", 3).Result; !strings.Contains(got, "has no complete set") {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT state FROM review_set"); got != "open" {
		t.Fatal(got)
	}
	assignReview(t, f, "RV-2", "claude-r2", 1)
	postReview(t, f, "RV-2", "claude-r2", 1, 0, "none=true")
	if got := specValue(t, f.Store.DB, "SELECT state FROM review_set"); got != "complete" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text='review round 1 of T-1 complete: RS-1' AND agent='dispatcher'"); got != "1" {
		t.Fatal(got)
	}
	for _, text := range []string{"families=['openai']", "families=['claude','openai']"} {
		if got := recordSet(t, f, 1, text, 3).Result; got != "rejected:families do not match RS-1" {
			t.Fatal(got)
		}
	}
	recordSet(t, f, 1, "families=['claude']", 0)
	if got := specValue(t, f.Store.DB, "SELECT state FROM review_set"); got != "recorded" {
		t.Fatal(got)
	}
	if got := recordSet(t, f, 1, "families=['claude']", 0).Result; got != "no-op" {
		t.Fatal(got)
	}
	ticketWrite(t, f, "human/terminal", "cancel", func(tx *store.Tx) (string, error) {
		return f.CancelReview(tx, Actor{"human/terminal", "human"}, "RS-1")
	}, 3)
}
func TestReviewWaiverCompletesOnlyWithPostedVerdict(t *testing.T) {
	for _, all := range []bool{true, false} {
		t.Run(fmt.Sprint(all), func(t *testing.T) {
			f := residentFactory(t)
			requestSet(t, f, 1, 1, "head", 0)
			if all {
				waiveReview(t, f, "RS-1", "claude", 0)
			} else {
				assignReview(t, f, "RV-1", "claude-r1", 1)
				postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
			}
			assignReview(t, f, "RV-2", "openai-r1", 1)
			waiveReview(t, f, "RS-1", "openai", 0)
			want := "complete"
			if all {
				want = "open"
			}
			if got := specValue(t, f.Store.DB, "SELECT state FROM review_set"); got != want {
				t.Fatal(got)
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text='review RV-2 claim 1 assigned; run jax whoami'"); got != "0" {
				t.Fatal("waived assignment remains")
			}
			postReview(t, f, "RV-2", "openai-r1", 1, 3, "none=true")
		})
	}
}
func TestReviewResubmitCancelsSetInTicketTransaction(t *testing.T) {
	f := residentFactory(t)
	requestSet(t, f, 1, 1, "head", 0)
	assignReview(t, f, "RV-1", "claude-r1", 1)
	postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
	assignReview(t, f, "RV-2", "openai-r1", 1)
	assignReview(t, f, "RV-2", "openai-r2", 2)
	// The trigger observes the state before the completion write, inside its transaction.
	if _, err := f.Store.DB.Exec(`CREATE TRIGGER require_cancel BEFORE UPDATE OF done_head_sha ON ticket WHEN NEW.id='T-1' AND EXISTS(SELECT 1 FROM review_set WHERE ticket=NEW.id AND state IN ('open','complete')) BEGIN SELECT RAISE(ABORT,'review set still live'); END`); err != nil {
		t.Fatal(err)
	}
	request(t, f, "done", RequestArgs{Claim: 1, SHA: "new-head", Ref: "17"}, 0)
	assertCancelledSet(t, f, "RS-1", 2)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text='review RV-2 claim 1 assigned; run jax whoami'"); got != "0" {
		t.Fatal("assignment remains")
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text='review round 1 of T-1 cancelled: RS-1'"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text GLOB 'review RV-* claim * assigned; run jax whoami'"); got != "0" {
		t.Fatal("stale assignment remains")
	}
	postReview(t, f, "RV-2", "openai-r1", 1, 3, "none=true")
	postReview(t, f, "RV-2", "openai-r2", 2, 3, "none=true")
	requestSet(t, f, 1, 1, "new-head", 0)
}
func assertCancelledSet(t *testing.T, f Factory, id string, count int) {
	t.Helper()
	if got := specValue(t, f.Store.DB, "SELECT state FROM review_set WHERE id=?", id); got != "cancelled" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM review_request WHERE set_id=? AND state='cancelled'", id); got != fmt.Sprint(count) {
		t.Fatal(got)
	}
}
func TestReviewRecordedSetSurvivesContinueResubmit(t *testing.T) {
	f := residentFactory(t)
	requestSet(t, f, 1, 1, "head", 0)
	assignReview(t, f, "RV-1", "claude-r1", 1)
	postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
	assignReview(t, f, "RV-2", "openai-r1", 1)
	postReview(t, f, "RV-2", "openai-r1", 1, 0, "none=true")
	recordSet(t, f, 1, "families=['claude','openai']\n"+findingText("F-1", "medium", "open"), 0)
	request(t, f, "done", RequestArgs{Claim: 1, SHA: "new-head", Ref: "17"}, 0)
	if got := specValue(t, f.Store.DB, "SELECT state FROM review_set"); got != "recorded" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM review_request WHERE state='posted'"); got != "2" {
		t.Fatal(got)
	}
	requestSet(t, f, 2, 1, "new-head", 0)
	if got := specValue(t, f.Store.DB, "SELECT round FROM review_set WHERE id='RS-2'"); got != "2" {
		t.Fatal(got)
	}
}
func TestReviewCancellationOnClaimReplacementAndInvalidation(t *testing.T) {
	for _, op := range []string{"assign", "replace", "invalidate", "blocked", "needs-user"} {
		t.Run(op, func(t *testing.T) {
			f := residentFactory(t)
			requestSet(t, f, 1, 1, "head", 0)
			switch op {
			case "assign":
				assignTicket(t, f, "T-1", "worker-2")
			case "replace":
				ticketWrite(t, f, "human/terminal", "ticket add", func(tx *store.Tx) (string, error) {
					return f.AddTickets(tx, []byte("[[ticket]]\nid='T-3'\nowns=['S-1']\n"), "T-1")
				}, 0)
			case "invalidate":
				ticketWrite(t, f, "human/terminal", "spec", func(tx *store.Tx) (string, error) { return "", (Spec{}).invalidate(tx, 2, []string{"T-1"}) }, 0)
			default:
				request(t, f, op, RequestArgs{Claim: 1, Question: "blocked"}, 0)
			}
			assertCancelledSet(t, f, "RS-1", 2)
		})
	}
}
func TestReviewCancellationRollback(t *testing.T) {
	f := residentFactory(t)
	requestSet(t, f, 1, 1, "head", 0)
	if _, err := f.Store.DB.Exec(`CREATE TRIGGER reject_completion BEFORE UPDATE OF done_head_sha ON ticket BEGIN SELECT RAISE(ABORT,'completion rejected'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := f.Store.Write(context.Background(), store.Request{Actor: "worker-1", Command: "req done"}, func(tx *store.Tx) (string, error) {
		return f.Request(tx, Actor{"worker-1", "worker"}, "done", "T-1", RequestArgs{Claim: 1, SHA: "new", Ref: "17"})
	})
	if err == nil || !strings.Contains(err.Error(), "completion rejected") {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT state FROM review_set"); got != "open" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text LIKE '%cancelled: RS-1'"); got != "0" {
		t.Fatal(got)
	}
}
func TestReviewSpecReachabilityAndFreeze(t *testing.T) {
	f := residentFactory(t)
	repo := filepath.Dir(f.Store.RepoPath)
	remote := t.TempDir()
	gitSpec(t, remote, "init", "--bare", "-q")
	gitSpec(t, repo, "remote", "add", "origin", remote)
	head := gitSpec(t, repo, "rev-parse", "HEAD")
	args := ReviewRequestArgs{SpecPath: "docs/design/idea/nested/spec.md", Head: head, Round: 1, PerFamily: 1}
	run := func(actor Actor, args ReviewRequestArgs, code int) store.Result {
		args, err := f.PrepareReviewRequest(context.Background(), args)
		return ticketWrite(t, f, actor.Name, "review request", func(tx *store.Tx) (string, error) {
			if err != nil {
				return "", err
			}
			return f.RequestReview(tx, actor, args)
		}, code)
	}
	architect := Actor{"architect", "architect"}
	if !strings.Contains(run(architect, args, 3).Result, "commit not pushed to jax/idea-idea") {
		t.Fatal("unpushed accepted")
	}
	gitSpec(t, repo, "push", remote, "HEAD:refs/heads/jax/idea-idea")
	run(architect, args, 0)
	commitSpec(t, repo)
	args.Head = gitSpec(t, repo, "rev-parse", "HEAD")
	args.Round = 2
	run(architect, args, 3)
	gitSpec(t, repo, "push", remote, "HEAD:refs/heads/jax/idea-idea")
	run(architect, args, 0)
	for _, p := range []string{"/docs/design/idea/nested/spec.md", "docs/design/idea/../spec.md", "docs/design/idea", "docs/design//spec.md", "docs/design/idea/../../x"} {
		bad := args
		bad.SpecPath = p
		run(architect, bad, 3)
	}
	ticketWrite(t, f, "other", "cancel", func(tx *store.Tx) (string, error) { return f.CancelReview(tx, Actor{"other", "architect"}, "RS-1") }, 3)
	ticketWrite(t, f, "architect", "cancel", func(tx *store.Tx) (string, error) { return f.CancelReview(tx, architect, "RS-1") }, 0)
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='merged'"); err != nil {
		t.Fatal(err)
	}
	spec := Spec{GitDir: f.Store.RepoPath, Dir: filepath.Join(filepath.Dir(f.Store.Path), "spec")}
	ticketWrite(t, f, "human/terminal", "freeze", func(tx *store.Tx) (string, error) {
		return spec.Freeze(tx, "[S-1] New idea\n", FreezeArgs{Path: filepath.Join(repo, "docs/design/idea/nested/spec.md")})
	}, 0)
	assertCancelledSet(t, f, "RS-2", 2)
	if got := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='spec_slug:v2'"); got != "idea" {
		t.Fatalf("frozen spec slug=%s want idea", got)
	}
}
func TestReviewShowAndWhoami(t *testing.T) {
	f := residentFactory(t)
	requestSet(t, f, 1, 1, "head", 0)
	assignReview(t, f, "RV-1", "claude-r1", 7)
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"claude-r1", "reviewer"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"reviews: resident", "assigned: RV-1 claim 7 T-1 head head", "session idea: none"} {
		if !strings.Contains(out.String(), text) {
			t.Fatal(out.String())
		}
	}
	postReview(t, f, "RV-1", "claude-r1", 7, 0, "none=true")
	for _, id := range []string{"RV-1", "RS-1"} {
		out.Reset()
		if err := f.ShowReview(context.Background(), id, &out); err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"RS-1 subject: T-1", "base:", "ticket claim: 1", "spec version: 1", "k: 1", "RV-1 family=claude", "none=true"} {
			if !strings.Contains(out.String(), text) {
				t.Fatal(out.String())
			}
		}
	}
	out.Reset()
	if err := f.Read(context.Background(), Actor{"claude-r1", "reviewer"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "assigned: none") {
		t.Fatal(out.String())
	}
}
func TestReviewPermissionsAndSubprocessMode(t *testing.T) {
	f := completedFactory(t)
	requestSet(t, f, 1, 1, "head", 3)
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"worker-1", "worker"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "reviews: subprocess") {
		t.Fatal(out.String())
	}
	// Recording keeps the existing ability to use a head supplied by the dispatcher.
	recordSet(t, f, 1, "families=['openai']", 0)
	for _, tc := range []struct {
		actor   Actor
		command string
		args    PermissionArgs
		want    bool
	}{
		{Actor{"r", "reviewer"}, "send", PermissionArgs{}, true},
		{Actor{"r", "reviewer"}, "review post", PermissionArgs{}, true},
		{Actor{"w", "worker"}, "review post", PermissionArgs{}, false},
		{Actor{"d", "dispatcher"}, "review request", PermissionArgs{}, true},
		{Actor{"a", "architect"}, "review request", PermissionArgs{Source: "spec.md"}, true},
		{Actor{"a", "architect"}, "review request", PermissionArgs{}, false},
		{Actor{"d", "dispatcher"}, "review request", PermissionArgs{Source: "spec.md"}, false},
		{Actor{"r", "reviewer"}, "review waive", PermissionArgs{}, false},
		{Actor{"a", "architect"}, "review cancel", PermissionArgs{Owner: "a", Source: "T-1"}, false},
	} {
		if got, _ := Allowed(tc.actor, tc.command, tc.args); got != tc.want {
			t.Fatalf("%+v: %v", tc, got)
		}
	}
}
func TestReviewerConfigFamilies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JAX_HOME", home)
	for _, tc := range []struct {
		text, want string
		resident   bool
	}{
		{"", "", false},
		{"[[agent]]\nname='r'\nrole='reviewer'\n", "reviewer r needs a family", false},
		{"[[agent]]\nname='r'\nrole='reviewer'\nfamily='openai'\n", "reviewers must cover at least two families", false},
		{"[[agent]]\nname='r'\nrole='reviewer'\nfamily='openai'\n[[agent]]\nname='s'\nrole='reviewer'\nfamily='claude'\n", "", true},
	} {
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.text), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig()
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%v want %s", err, tc.want)
			}
		} else if err != nil || cfg.ResidentReviews() != tc.resident {
			t.Fatalf("%+v %v", cfg, err)
		}
	}
}

func TestReviewMergeCancelsUnrecordedSets(t *testing.T) {
	f, dir, pr := readyFixture(t, readyBinary(t))
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "c-r", Role: "reviewer", Family: "claude"}, AgentConfig{Name: "o-r", Role: "reviewer", Family: "openai"})
	head := specValue(t, f.Store.DB, "SELECT done_head_sha FROM ticket WHERE id='T-1'")
	requestSet(t, f, 2, 1, head, 0)
	pr["state"] = "MERGED"
	writeReadyPR(t, dir, pr)
	if err := f.passMerges(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertCancelledSet(t, f, "RS-1", 2)
}

func TestReviewCancellationKeepsDeliveredAssignment(t *testing.T) {
	f := residentFactory(t)
	requestSet(t, f, 1, 1, "head", 0)
	assignReview(t, f, "RV-1", "claude-r1", 1)
	if _, err := f.Store.DB.Exec("UPDATE outbox SET delivered_at='now' WHERE text='review RV-1 claim 1 assigned; run jax whoami'"); err != nil {
		t.Fatal(err)
	}
	ticketWrite(t, f, "human/terminal", "cancel", func(tx *store.Tx) (string, error) {
		return f.CancelReview(tx, Actor{"human/terminal", "human"}, "RS-1")
	}, 0)
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE text='review RV-1 claim 1 assigned; run jax whoami'"); got != "1" {
		t.Fatal(got)
	}
	if got := recordSet(t, f, 1, "families=['claude']", 3).Result; !strings.Contains(got, "has no complete set") {
		t.Fatal(got)
	}
}

func TestReviewReplayAndReRequestAfterPoolShrinks(t *testing.T) {
	f := residentFactory(t)
	original := requestSet(t, f, 1, 2, "head", 0)
	var agents []AgentConfig
	for _, agent := range f.Config.Agents {
		if agent.Name != "claude-r2" {
			agents = append(agents, agent)
		}
	}
	f.Config.Agents = agents
	if got := requestSet(t, f, 1, 2, "head", 0); got.Result != original.Result {
		t.Fatalf("replay=%+v want %+v", got, original)
	}
	ticketWrite(t, f, "human/terminal", "cancel", func(tx *store.Tx) (string, error) {
		return f.CancelReview(tx, Actor{"human/terminal", "human"}, "RS-1")
	}, 0)
	if got := requestSet(t, f, 1, 2, "head", 0); got.Result != "RS-2 RV-5 RV-6 RV-7 RV-8" {
		t.Fatal(got)
	}
	wantState(t, f, "2", "SELECT per_family FROM review_set WHERE id='RS-2'")
	wantState(t, f, "4", "SELECT count(*) FROM review_request WHERE set_id='RS-2' AND state='queued'")
}

func TestFreezeRecordsCompletedSpecReviews(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected=%t", reject), func(t *testing.T) {
			s, spec := specFixture(t)
			f := Factory{Store: s, Config: Config{Agents: []AgentConfig{
				{Name: "claude-r", Role: "reviewer", Family: "claude"},
				{Name: "openai-r", Role: "reviewer", Family: "openai"},
			}}}
			repo := filepath.Dir(s.RepoPath)
			path := filepath.Join(repo, "docs", "design", "idea", "spec.md")
			writeFile(t, path, []byte(originalSpec))
			gitSpec(t, repo, "add", "docs")
			commitSpec(t, repo)
			origin := t.TempDir()
			gitSpec(t, origin, "init", "--bare", "-q")
			gitSpec(t, repo, "remote", "add", "origin", origin)
			gitSpec(t, repo, "push", "origin", "HEAD:refs/heads/jax/idea-idea")
			for round := 1; round <= 2; round++ {
				args, err := f.PrepareReviewRequest(context.Background(), ReviewRequestArgs{
					SpecPath: "docs/design/idea/spec.md", Head: "HEAD", Round: round, PerFamily: 1,
				})
				if err != nil {
					t.Fatal(err)
				}
				ticketWrite(t, f, "architect", "review request", func(tx *store.Tx) (string, error) {
					return f.RequestReview(tx, Actor{"architect", "architect"}, args)
				}, 0)
			}
			for i, reviewer := range []string{"claude-r", "openai-r", "claude-r", "openai-r"} {
				id := fmt.Sprintf("RV-%d", i+1)
				assignReview(t, f, id, reviewer, 1)
				if i < 3 {
					postReview(t, f, id, reviewer, 1, 0, "none=true")
				}
			}
			wantState(t, f, "complete", "SELECT state FROM review_set WHERE id='RS-1'")
			wantState(t, f, "open", "SELECT state FROM review_set WHERE id='RS-2'")
			var doorbellCount int
			if err := s.DB.QueryRow("SELECT count(*) FROM outbox").Scan(&doorbellCount); err != nil {
				t.Fatal(err)
			}
			args := FreezeArgs{Path: path, Architects: map[string]string{"architect": repo}}
			code := 0
			if reject {
				code = 3
				args.ReadTickets = func() ([]byte, error) { return []byte("invalid["), nil }
				args.Cut = func(tx *store.Tx, data []byte) (string, error) { return f.AddTickets(tx, data) }
			}
			result := specWrite(t, s, func(tx *store.Tx) (string, error) {
				return spec.Freeze(tx, originalSpec, args)
			}, code)
			if reject {
				if !strings.HasPrefix(result.Result, "rejected:tickets.toml:") {
					t.Fatal(result)
				}
				wantState(t, f, "complete", "SELECT state FROM review_set WHERE id='RS-1'")
				wantState(t, f, "open", "SELECT state FROM review_set WHERE id='RS-2'")
				wantState(t, f, "3", "SELECT count(*) FROM review_request WHERE state='posted' AND verdict='none=true'")
				wantState(t, f, "1", "SELECT count(*) FROM review_request WHERE state='assigned'")
				wantState(t, f, fmt.Sprint(doorbellCount), "SELECT count(*) FROM outbox")
				wantState(t, f, "0", "SELECT count(*) FROM spec")
				return
			}
			wantState(t, f, "recorded", "SELECT state FROM review_set WHERE id='RS-1'")
			wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id='RS-1' AND state='posted' AND verdict='none=true'")
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='review round 1 of spec:idea complete: RS-1'")
			wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text='review round 1 of spec:idea cancelled: RS-1'")
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text LIKE '%RS-1'")
			assertCancelledSet(t, f, "RS-2", 2)
			wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='architect' AND text='review round 2 of spec:idea cancelled: RS-2'")
			wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text='review RV-4 claim 1 assigned; run jax whoami'")
			wantState(t, f, "1", "SELECT count(*) FROM spec")
		})
	}
}

func TestReviewSizeExceedingPoolWaitsAndCompletesAfterWaiver(t *testing.T) {
	f, _ := fakeFreezeRuntime(t, residentFactory(t))
	ensureTestOrigin(t, f)
	var agents []AgentConfig
	for _, a := range f.Config.Agents {
		if a.Role == "reviewer" && a.Name != "claude-r2" {
			a.CLI = []string{"agent"}
			agents = append(agents, a)
		}
	}
	f.Config.Agents = agents
	agentsPass(t, f)

	if got := requestSet(t, f, 1, 2, "head", 0); got.Result != "RS-1 RV-1 RV-2 RV-3 RV-4" {
		t.Fatal(got)
	}
	wantState(t, f, "2", "SELECT per_family FROM review_set WHERE id='RS-1'")
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE set_id='RS-1' AND family='claude' AND state='queued'")
	reviewPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM review_request WHERE family='claude' AND state='assigned' AND reviewer='claude-r1'")
	wantState(t, f, "1", "SELECT count(*) FROM review_request WHERE family='claude' AND state='queued' AND reviewer IS NULL")
	wantState(t, f, "2", "SELECT count(*) FROM review_request WHERE family='openai' AND state='assigned'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked' AND state='open' AND body='no live claude reviewer for RS-1'")
	reviewPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked' AND state='open' AND ticket IS NULL AND body='no live claude reviewer for RS-1'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked'")
	postReview(t, f, "RV-1", "claude-r1", 1, 0, "none=true")
	postReview(t, f, "RV-3", "openai-r1", 1, 0, "none=true")
	postReview(t, f, "RV-4", "openai-r2", 1, 0, "none=true")
	reviewPass(t, f)
	wantState(t, f, "open", "SELECT state FROM review_set WHERE id='RS-1'")
	wantState(t, f, "1", "SELECT count(*) FROM review_request WHERE family='claude' AND state='queued'")
	wantState(t, f, "1", "SELECT count(*) FROM item WHERE kind='blocked'")

	waiveReview(t, f, "RS-1", "claude", 0)
	wantState(t, f, "complete", "SELECT state FROM review_set WHERE id='RS-1'")
	wantState(t, f, "3", "SELECT count(*) FROM review_request WHERE state='posted'")
	wantState(t, f, "waived", "SELECT state FROM review_request WHERE id='RV-2'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text='review round 1 of T-1 complete: RS-1'")
}

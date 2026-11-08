package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func runBookkeep(t *testing.T, f Factory, fn func(*store.Tx) error) {
	t.Helper()
	if err := f.Store.Bookkeep(context.Background(), store.Request{Actor: "pass", Command: "monitor"}, fn); err != nil {
		t.Fatal(err)
	}
}
func setNow(t *testing.T, minutes int) {
	t.Helper()
	t.Setenv("JAX_TEST_NOW", time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC).Add(time.Duration(minutes)*time.Minute).Format(time.RFC3339))
}
func inProgressFixture(t *testing.T) Factory {
	t.Helper()
	f := assignedFixture(t)
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	if _, err := f.Store.DB.Exec("UPDATE agent SET handle='live',spawned_at='2026-11-05T00:00:00Z',last_state='idle',last_hook='stop',last_hook_at='2026-11-05T00:00:00Z' WHERE name='worker-1'"); err != nil {
		t.Fatal(err)
	}
	return f
}
func TestPassPushesOnlyNewCurrentHeads(t *testing.T) {
	f := remoteFactory(t)
	assignTicket(t, f, "T-1", "worker-1")
	request(t, f, "start", RequestArgs{Claim: 1}, 0)
	ctx := context.Background()
	repo := filepath.Dir(f.Store.RepoPath)
	if err := f.passPushes(ctx); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT COALESCE(last_push_at,'none') FROM assignment WHERE ticket='T-1'"); got != "none" {
		t.Fatal(got)
	}
	head := gitSpec(t, repo, "rev-parse", "HEAD")
	gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	if err := f.passPushes(ctx); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT last_push_sha||'/'||last_push_at FROM assignment WHERE ticket='T-1'"); got != head+"/2026-11-05T00:00:00Z" {
		t.Fatal(got)
	}
	setNow(t, 2)
	if err := f.passPushes(ctx); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT last_push_at FROM assignment WHERE ticket='T-1'"); got != "2026-11-05T00:00:00Z" {
		t.Fatal("unchanged head refreshed progress", got)
	}
	commitSpec(t, repo)
	head = gitSpec(t, repo, "rev-parse", "HEAD")
	gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	if err := f.passPushes(ctx); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT last_push_sha||'/'||last_push_at FROM assignment WHERE ticket='T-1'"); got != head+"/2026-11-05T00:02:00Z" {
		t.Fatal(got)
	}
	if _, err := f.Store.DB.Exec("UPDATE ticket SET status='done' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	setNow(t, 4)
	commitSpec(t, repo)
	gitSpec(t, repo, "push", "-q", "origin", "HEAD:refs/heads/jax/T-1-c1")
	if err := f.passPushes(ctx); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT last_push_at FROM assignment WHERE ticket='T-1'"); got != "2026-11-05T00:02:00Z" {
		t.Fatal("non-progress claim updated", got)
	}
}
func TestMessageExpiryUsesReminderColumnAndReplies(t *testing.T) {
	f := ticketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	if _, err := f.Store.DB.Exec(`INSERT INTO message(id,at,sender,recipient,body,expect_by,reply_to) VALUES
 ('M-1','old','worker-1','worker-2','question','2026-11-04T23:59:59Z',NULL),
 ('M-2','old','worker-1','worker-2','answered','2026-11-04T23:59:59Z',NULL),
 ('M-3','old','worker-2','worker-1','reply',NULL,'M-2'),
 ('M-4','old','worker-1','worker-2','future','2026-11-05T00:01:00Z',NULL),
 ('M-5','old','worker-1','worker-2','no expectation',NULL,NULL)`); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 2; n++ {
		if err := f.passMessages(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='no answer from worker-2 (M-1)' AND ticket IS NULL"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE agent='worker-2' AND text='worker-1 is waiting on M-1' AND ticket IS NULL"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM message WHERE reminded_at IS NOT NULL"); got != "1" {
		t.Fatal(got)
	}
	if got := specValue(t, f.Store.DB, "SELECT reminded_at FROM message WHERE id='M-1'"); got != "2026-11-05T00:00:00Z" {
		t.Fatal(got)
	}
}
func TestMessageReminderAtomic(t *testing.T) {
	f := ticketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	if _, err := f.Store.DB.Exec("INSERT INTO message(id,at,sender,recipient,body,expect_by) VALUES('M-1','old','worker-1','worker-2','q','2026-11-04T00:00:00Z');CREATE TRIGGER fail_reminder BEFORE INSERT ON outbox WHEN NEW.agent='worker-2' BEGIN SELECT RAISE(ABORT,'reminder failure');END"); err != nil {
		t.Fatal(err)
	}
	err := f.passMessages(context.Background())
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox"); got != "0" {
		t.Fatal("partial reminder", got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM message WHERE reminded_at IS NOT NULL"); got != "0" {
		t.Fatal("reminder consumed before commit", got)
	}
}
func TestDispatcherDoorbellClaimsUnseenItemsAtomically(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(fmt.Sprint(configured), func(t *testing.T) {
			f := ticketFixture(t)
			if !configured {
				f.Config.Agents = f.Config.Agents[:2]
			}
			runBookkeep(t, f, f.EnsureAgents)
			runBookkeep(t, f, func(tx *store.Tx) error {
				for _, body := range []string{"one", "two"} {
					if _, err := addItem(tx, "question", "", body, false); err != nil {
						return err
					}
				}
				return nil
			})
			for i := 0; i < 2; i++ {
				if err := f.passDispatcher(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			want := "0"
			if configured {
				want = "2"
			}
			if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE seen_at IS NOT NULL"); got != want {
				t.Fatal(got)
			}
			if configured {
				if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox WHERE agent='dispatcher' AND text='new: N-1, N-2; run jax needs-you' AND ticket IS NULL"); got != "1" {
					t.Fatal(got)
				}
			} else if got := specValue(t, f.Store.DB, "SELECT count(*) FROM outbox"); got != "0" {
				t.Fatal(got)
			}
		})
	}
	f := ticketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	runBookkeep(t, f, func(tx *store.Tx) error { _, err := addItem(tx, "question", "", "one", false); return err })
	if _, err := f.Store.DB.Exec("CREATE TRIGGER fail_dispatch BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT,'dispatch failure');END"); err != nil {
		t.Fatal(err)
	}
	err := f.passDispatcher(context.Background())
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatalf("expected SQLITE_CONSTRAINT_TRIGGER: %v", err)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM item WHERE seen_at IS NOT NULL"); got != "0" {
		t.Fatal("seen without doorbell", got)
	}
}
func TestExportPushRateLimitAndFailure(t *testing.T) {
	f := ticketFixture(t)
	ctx := context.Background()
	if err := f.Export(ctx); err != nil {
		t.Fatal(err)
	}
	export := filepath.Join(filepath.Dir(f.Store.Path), "export")
	remote := t.TempDir()
	gitSpec(t, remote, "init", "--bare", "-q")
	gitSpec(t, export, "remote", "add", "backup", remote)
	f.Config.ExportRemote = "backup"
	for i := 0; i < 2; i++ {
		if err := f.passExportPush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	old := gitSpec(t, remote, "rev-parse", "refs/heads/main")
	if got := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='last_push_at'"); got != "2026-11-05T00:00:00Z" {
		t.Fatal(got)
	}
	commitSpec(t, export)
	setNow(t, 9)
	if err := f.passExportPush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := gitSpec(t, remote, "rev-parse", "refs/heads/main"); got != old {
		t.Fatal("pushed too early")
	}
	setNow(t, 10)
	if err := f.passExportPush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := gitSpec(t, remote, "rev-parse", "refs/heads/main"); got == old {
		t.Fatal("did not push at interval")
	}
	f.Config.ExportRemote = "missing"
	setNow(t, 20)
	if err := f.passExportPush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := specValue(t, f.Store.DB, "SELECT value FROM kv WHERE key='last_push_at'"); got != "2026-11-05T00:10:00Z" {
		t.Fatal("failure refreshed push", got)
	}
	if got := specValue(t, f.Store.DB, "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%' AND detail LIKE '%export push%'"); got != "1" {
		t.Fatal(got)
	}
	f.Config.ExportRemote = ""
	if err := f.passExportPush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(gitSpec(t, export, "remote", "get-url", "backup")); got != remote {
		t.Fatal(got)
	}
}

func TestPushPollDoesNotWriteAClaimThatChangedDuringGit(t *testing.T) {
	for _, change := range []string{"done", "claim"} {
		t.Run(change, func(t *testing.T) {
			f := inProgressFixture(t)
			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("JAX_PUSH_STARTED", started)
			t.Setenv("JAX_PUSH_RELEASE", release)
			script := `#!/bin/sh
: > "$JAX_PUSH_STARTED"
while [ ! -f "$JAX_PUSH_RELEASE" ];do sleep .01;done
printf 'new-head\trefs/heads/jax/T-1-c1\n'
`
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- f.passPushes(ctx) }()
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("git poll ended early: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(5 * time.Millisecond):
				}
			}
			sql := "UPDATE ticket SET status='done' WHERE id='T-1'"
			if change == "claim" {
				sql = "UPDATE ticket SET claim=2 WHERE id='T-1'"
			}
			if _, err := f.Store.DB.Exec(sql); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := specValue(t, f.Store.DB, "SELECT COALESCE(last_push_sha,'none') FROM assignment WHERE ticket='T-1' AND claim=1"); got != "none" {
				t.Fatal("wrote retired claim", got)
			}
		})
	}
}

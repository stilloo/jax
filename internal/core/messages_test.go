package core

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestPeekRedactionPatterns(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG", "AWS_SECRET_ACCESS_KEY=[redacted]"},
		{"export OPENAI_API_KEY=abcd1234efgh", "export OPENAI_API_KEY=[redacted]"},
		{`"api_key": "sk-live-abc"`, `"api_key": [redacted]`},
		{"'password' => 'hunter22'", "'password' => [redacted]"},
		{"github_pat_11AAAAAAA0abcdefghijklmnop", "[redacted]"},
		{"github_pat_" + strings.Repeat("A", 22) + "_" + strings.Repeat("b", 59), "[redacted]"},
		{"ghp_" + strings.Repeat("a", 20) + "_visible", "[redacted]_visible"},
		{"Authorization: Basic dXNlcjpwYXNzd29yZA==", "Authorization: Basic [redacted]"},
		{"https://user:s3cret@github.com/x", "https://user:[redacted]@github.com/x"},
		{"token_bucket = 5", "token_bucket = 5"}, {"the secret is out", "the secret is out"},
		{"sk-abcdefgh_123", "[redacted]"}, {"ghp_12345678901234567890", "[redacted]"}, {"gho_12345678901234567890", "[redacted]"}, {"ghu_12345678901234567890", "[redacted]"}, {"ghs_12345678901234567890", "[redacted]"}, {"ghr_12345678901234567890", "[redacted]"},
		{"AKIA1234567890123456", "[redacted]"}, {"xoxb-abc-123", "[redacted]"}, {"xoxa-abc-123 xoxp-abc-123 xoxr-abc-123 xoxs-abc-123", "[redacted] [redacted] [redacted] [redacted]"}, {"Bearer abcdefgh+/=", "[redacted]"}, {"BEARER\tabcdefgh", "[redacted]"},
		{"-----BEGIN RSA PRIVATE KEY-----\nsecret data\n-----END RSA PRIVATE KEY-----\npublic", "[redacted]\npublic"},
		{"-----BEGIN OPENSSH PRIVATE KEY-----\ntruncated", "[redacted]"},
		{"api_key: abc token=xyz SECRET : z Password=q api-key=xx apikey=yy", "api_key: [redacted] token=[redacted] SECRET : [redacted] Password=[redacted] api-key=[redacted] apikey=[redacted]"},
		{"sk-abcdefgh ghp_12345678901234567890", "[redacted] [redacted]"}, {"token_bucket = 40 sk-short", "token_bucket = 40 sk-short"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			if got := redact(tc.in); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}
func TestPeekUsesCaptureAndDoesNotWriteStore(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	agentsPass(t, f)
	dir := t.TempDir()
	request := filepath.Join(dir, "request")
	t.Setenv("JAX_CAPTURE_REQUEST", request)
	script := `#!/bin/sh
cat > "$JAX_CAPTURE_REQUEST"
printf '{"text":"token=secret token_bucket=20"}'
`
	if err := os.WriteFile(filepath.Join(dir, "jax-runtime-live"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	before := domainSnapshot(t, f.Store)
	logs := specValue(t, f.Store.DB, "SELECT count(*) FROM log")
	for _, actor := range []Actor{{"human", "human"}, {"dispatcher", "dispatcher"}} {
		var out bytes.Buffer
		if err := f.Peek(context.Background(), actor, "worker-1", 40, &out); err != nil {
			t.Fatal(err)
		}
		if out.String() != "token=[redacted] token_bucket=20" {
			t.Fatal(out.String())
		}
	}
	data, err := os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		Handle string
		Lines  int
	}
	if err := json.Unmarshal(data, &req); err != nil {
		t.Fatal(err)
	}
	if req.Lines != 40 || req.Handle == "" {
		t.Fatal(req)
	}
	if before != domainSnapshot(t, f.Store) || logs != specValue(t, f.Store.DB, "SELECT count(*) FROM log") {
		t.Fatal("peek wrote store")
	}
	var out bytes.Buffer
	if err := f.Peek(context.Background(), Actor{"worker-1", "worker"}, "worker-1", 40, &out); store.ExitCode(err) != 3 {
		t.Fatal(err)
	}
	if err := f.Peek(context.Background(), Actor{"human", "human"}, "missing", 40, &out); store.ExitCode(err) != 4 {
		t.Fatal(err)
	}
}
func TestSendRoundTrip(t *testing.T) {
	f := assignedFixture(t)
	args := SendArgs{Expect: "30m", Ticket: "T-1"}
	send := func(sender, recipient, text string, args SendArgs, want int) store.Result {
		return ticketWrite(t, f, sender, "send", func(tx *store.Tx) (string, error) { return f.Send(tx, Actor{sender, "worker"}, recipient, text, args) }, want)
	}
	if r := send("worker-1", "worker-2", "question", args, 0); r.Result != "M-1" {
		t.Fatal(r)
	}
	wantState(t, f, "worker-1/worker-2/T-1/2026-11-05T00:30:00Z", "SELECT sender||'/'||recipient||'/'||ticket||'/'||expect_by FROM message WHERE id='M-1'")
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE text='M-1 from worker-1; run jax inbox' AND ticket='T-1'")
	if r := send("worker-1", "worker-2", "question", SendArgs{Expect: "60m"}, 0); r.Result != "no-op" {
		t.Fatal(r)
	}
	wantState(t, f, "1", "SELECT count(*) FROM message")
	var inbox string
	ticketWrite(t, f, "worker-2", "inbox", func(tx *store.Tx) (string, error) {
		var err error
		inbox, err = f.Inbox(tx, Actor{"worker-2", "worker"})
		return "applied", err
	}, 0)
	if !strings.Contains(inbox, "M-1 from worker-1 [T-1] [expect by 2026-11-05T00:30:00Z]\nquestion") {
		t.Fatal(inbox)
	}
	wantState(t, f, "1", "SELECT count(*) FROM message WHERE read_at IS NOT NULL")
	ticketWrite(t, f, "worker-2", "inbox", func(tx *store.Tx) (string, error) {
		text, err := f.Inbox(tx, Actor{"worker-2", "worker"})
		if text != "" {
			t.Fatal("inbox repeated a read message", text)
		}
		return "applied", err
	}, 0)

	send("worker-2", "worker-1", "answer", SendArgs{ReplyTo: "M-1"}, 0)
	wantState(t, f, "1", "SELECT count(*) FROM message WHERE id='M-1' AND expect_by IS NULL")
	setNow(t, 31)
	if err := f.passMessages(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM outbox WHERE text LIKE 'no answer%'")
	var who bytes.Buffer
	if err := f.Read(context.Background(), Actor{"worker-1", "worker"}, "whoami", "", false, &who); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(who.String(), "M-2") {
		t.Fatal("whoami lacks unread ids", who.String())
	}
	ticketWrite(t, f, "worker-1", "inbox", func(tx *store.Tx) (string, error) {
		text, err := f.Inbox(tx, Actor{"worker-1", "worker"})
		if !strings.Contains(text, "M-2 from worker-2 [re M-1]") {
			t.Fatal("reply context missing", text)
		}
		return "applied", err
	}, 0)
	send("worker-1", "worker-2", "question", args, 0)
	wantState(t, f, "3", "SELECT count(*) FROM message")
	send("worker-1", "missing", "no", SendArgs{}, 4)
	send("worker-1", "human/terminal", "no", SendArgs{}, 3)
	for _, arg := range []SendArgs{{Expect: "bad"}, {Expect: "-1m"}, {ReplyTo: "missing"}, {ReplyTo: "M-1"}, {Ticket: "missing"}} {
		want := 3
		if arg.Ticket != "" {
			want = 4
		}
		send("worker-1", "worker-2", "bad", arg, want)
	}
}
func TestInboxOnlyReadsCallerAndIsAtomic(t *testing.T) {
	f := ticketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	execState(t, f, "INSERT INTO message(id,at,sender,recipient,body) VALUES('M-1','old','worker-1','worker-2','one'),('M-2','old','worker-2','worker-1','two');CREATE TRIGGER fail_read BEFORE UPDATE ON message BEGIN SELECT RAISE(ABORT,'read failure');END")
	_, err := f.Store.Write(context.Background(), store.Request{Actor: "worker-2", Command: "inbox"}, func(tx *store.Tx) (string, error) {
		_, err := f.Inbox(tx, Actor{"worker-2", "worker"})
		return "applied", err
	})
	if err == nil {
		t.Fatal("read failure ignored")
	}
	wantState(t, f, "0", "SELECT count(*) FROM message WHERE read_at IS NOT NULL")
	execState(t, f, "DROP TRIGGER fail_read")
	ticketWrite(t, f, "worker-2", "inbox", func(tx *store.Tx) (string, error) {
		text, err := f.Inbox(tx, Actor{"worker-2", "worker"})
		if strings.Contains(text, "two") {
			t.Fatal("read another caller's mail")
		}
		return "applied", err
	}, 0)
	wantState(t, f, "1", "SELECT count(*) FROM message WHERE read_at IS NOT NULL")
}

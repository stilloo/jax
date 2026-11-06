package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stilloo/jax/internal/store"
)

func TestSnapshotIncludesNewerSchema(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git: %v %s", err, out)
	}
	s, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB.Exec(`ALTER TABLE agent ADD COLUMN future TEXT; INSERT INTO agent(name,future) VALUES('worker','new column'); CREATE TABLE future_table(id INTEGER PRIMARY KEY, extra TEXT); INSERT INTO future_table VALUES(7,'new table'); UPDATE kv SET value='2' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO spec VALUES(1,'[S-1] Example','head','["*"]','[]','2026-11-05T00:00:00Z','human/terminal');
 INSERT INTO ticket(id,title,body,epoch,owns,status,owner,claim,spec_read,updated_at) VALUES('T-1','Title','Body',1,'["S-1"]','done','worker',1,1,'2026-11-05T00:00:00Z');
 INSERT INTO assignment(ticket,claim,owner,base_sha,at) VALUES('T-1',1,'worker','head','2026-11-05T00:00:00Z');
 INSERT INTO item(id,kind,ticket,body,spec_version,state,answer,answered_by,created_at,created_by) VALUES('N-1','question','T-1','Question',1,'answered','Answer','human/terminal','2026-11-05T00:00:00Z','worker');
 INSERT INTO review_round VALUES('T-1',1,1,1,'head','[]',0,'accepted','2026-11-05T00:00:00Z','dispatcher');
 INSERT INTO finding(ticket,claim,round,finding,severity,state) VALUES('T-1',1,1,'F-1','low','fixed');
 INSERT INTO taste(at,item,fork,pick,why) VALUES('2026-11-05T00:00:00Z','N-1','Question','Answer','Reason');
 INSERT INTO message(id,at,sender,recipient,body) VALUES('M-1','2026-11-05T00:00:00Z','worker','dispatcher','Message');
 INSERT INTO outbox(agent,text,created_at) VALUES('worker','Doorbell','2026-11-05T00:00:00Z');
 INSERT INTO log(at,actor,command,kind,result,detail) VALUES('2026-11-05T00:00:00Z','pass','pass','request','applied','{}');`); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(filepath.Dir(s.Path), "spec"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(s.Path), "spec", "v1.md"), []byte("[S-1] Example"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := (Factory{Store: s}).Export(context.Background()); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(filepath.Dir(s.Path), "export")
	file, err := os.Open(filepath.Join(root, "snapshot.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	seen := map[string]bool{}
	future := false
	column := false
	last := ""
	for scanner.Scan() {
		var row struct {
			Table string         `json:"table"`
			Row   map[string]any `json:"row"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		if row.Table < last {
			t.Fatal("snapshot tables not sorted")
		}
		last = row.Table
		seen[row.Table] = true
		if row.Table == "future_table" && row.Row["extra"] == "new table" {
			future = true
		}
		if row.Table == "agent" && row.Row["future"] == "new column" {
			column = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"spec", "ticket", "assignment", "item", "review_round", "finding", "taste", "message", "outbox", "log", "agent", "kv", "future_table"} {
		if !seen[table] {
			t.Fatalf("snapshot missing table %s", table)
		}
	}
	ticket, err := os.ReadFile(filepath.Join(root, "tickets", "T-1.md"))
	if err != nil || !strings.Contains(string(ticket), "Answer") || !strings.Contains(string(ticket), "accepted") {
		t.Fatalf("ticket export=%s %v", ticket, err)
	}
	spec, err := os.ReadFile(filepath.Join(root, "spec", "v1.md"))
	if err != nil || string(spec) != "[S-1] Example" {
		t.Fatalf("spec export=%s %v", spec, err)
	}
	if !future || !column || !seen["kv"] {
		t.Fatalf("snapshot missing newer fields: %v %v %v", future, column, seen)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "index.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".git", "hooks"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("INSERT INTO future_table VALUES(8,'second row')"); err != nil {
		t.Fatal(err)
	}
	if err := (Factory{Store: s}).Export(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "-C", root, "log", "-1", "--format=%an <%ae>").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "jax <jax@localhost>" {
		t.Fatalf("author: %s %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".git", "index.lock")); !os.IsNotExist(err) {
		t.Fatalf("index lock: %v", err)
	}
}

func TestSnapshotIsConsistent(t *testing.T) {
	t.Setenv("JAX_HOME", t.TempDir())
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git: %v %s", err, out)
	}
	s, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB.Exec("CREATE TABLE aaa_marker(revision INTEGER,payload TEXT); CREATE TABLE zzz_marker(revision INTEGER); INSERT INTO aaa_marker VALUES(0,?); INSERT INTO zzz_marker VALUES(0)", strings.Repeat("x", 1<<20)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("INSERT INTO item(id,kind,body,spec_version,created_at,created_by) VALUES('N-1','question','0',0,'2026-11-05T00:00:00Z','worker')"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	ready := make(chan struct{})
	var writes atomic.Int64
	go func() {
		for revision := 1; ; revision++ {
			tx, err := s.DB.BeginTx(ctx, nil)
			if err != nil {
				done <- err
				return
			}
			if _, err = tx.ExecContext(ctx, "UPDATE aaa_marker SET revision=?; UPDATE zzz_marker SET revision=?; UPDATE item SET body=? WHERE id='N-1'", revision, revision, revision); err == nil {
				err = tx.Commit()
			} else {
				tx.Rollback()
			}
			if err != nil {
				done <- err
				return
			}
			writes.Add(1)
			if revision == 1 {
				close(ready)
			}
			select {
			case <-ctx.Done():
				done <- ctx.Err()
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	defer func() {
		cancel()
		err := <-done
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("writer: %v", err)
		}
	}()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not start")
	}
	for i := 0; i < 3; i++ {
		if err := (Factory{Store: s}).Export(context.Background()); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(filepath.Join(filepath.Dir(s.Path), "export", "snapshot.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(file)
		var first, last, body any
		for {
			var record struct {
				Table string         `json:"table"`
				Row   map[string]any `json:"row"`
			}
			err := decoder.Decode(&record)
			if err == io.EOF {
				break
			}
			if err != nil {
				file.Close()
				t.Fatal(err)
			}
			if record.Table == "aaa_marker" {
				first = record.Row["revision"]
			}
			if record.Table == "item" {
				body = record.Row["body"]
			}
			if record.Table == "zzz_marker" {
				last = record.Row["revision"]
			}
		}
		file.Close()
		markdown, err := os.ReadFile(filepath.Join(filepath.Dir(s.Path), "export", "needs-you.md"))
		if err != nil {
			t.Fatal(err)
		}
		_, payload, _ := strings.Cut(string(markdown), "```json\n")
		payload, _, _ = strings.Cut(payload, "\n```")
		var digest NeedsYou
		if err := json.Unmarshal([]byte(payload), &digest); err != nil {
			t.Fatal(err)
		}
		if len(digest.Items) != 1 || digest.Items[0].Body != body || fmt.Sprint(first) != body {
			t.Fatalf("digest differs from snapshot: first=%v body=%v digest=%+v", first, body, digest.Items)
		}
		if first == nil || first != last {
			t.Fatalf("mixed database snapshots: first=%v last=%v", first, last)
		}
	}
	if writes.Load() < 2 {
		t.Fatal("writer did not overlap exports")
	}
}

func TestExportNeedsYou(t *testing.T) {
	f := completedFactory(t)
	for i := 1; i <= 11; i++ {
		addAnswerItem(t, f, fmt.Sprintf("N-%d", i), "question")
	}
	if _, err := f.Store.DB.Exec("UPDATE item SET urgent=1 WHERE id='N-10'"); err != nil {
		t.Fatal(err)
	}
	for _, result := range []string{"pass", "fail"} {
		gateRow(t, f, 17, "head", result, "2026-11-05T00:00:00Z")
		want, err := f.NeedsYou(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Export(context.Background()); err != nil {
			t.Fatal(err)
		}
		markdown, err := os.ReadFile(filepath.Join(filepath.Dir(f.Store.Path), "export", "needs-you.md"))
		if err != nil {
			t.Fatal(err)
		}
		_, payload, _ := strings.Cut(string(markdown), "```json\n")
		payload, _, _ = strings.Cut(payload, "\n```")
		var got NeedsYou
		if err := json.Unmarshal([]byte(payload), &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("export needs-you=%+v want %+v", got, want)
		}
	}
}

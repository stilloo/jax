package store

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	_ "modernc.org/sqlite"
)

func TestSchemaMatchesDesign(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "jax.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := create(context.Background(), db, "/repo/.git", Migrations); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"spec":           {"version", "text", "basis_commit", "affects", "reserved", "created_at", "actor"},
		"ticket":         {"id", "title", "body", "epoch", "owns", "deps", "size", "external_id", "status", "owner", "claim", "spec_read", "done_pr", "done_head_sha", "done_spec_version", "done_family", "active_s", "rev", "started_at", "updated_at", "added_by"},
		"assignment":     {"ticket", "claim", "owner", "base_sha", "pr", "pr_merged_seen", "last_push_sha", "last_push_at", "at"},
		"item":           {"id", "kind", "ticket", "body", "spec_version", "urgent", "state", "answer", "answered_by", "answered_at", "answer_source", "seen_at", "pushed_at", "created_at", "created_by"},
		"review_round":   {"ticket", "claim", "round", "spec_version", "head_sha", "families", "unresolved", "verdict", "at", "actor"},
		"review_set":     {"id", "subject", "idea", "round", "ticket", "claim", "head_sha", "path", "per_family", "state", "spec_version", "base_sha", "requested_by", "requested_at"},
		"review_request": {"id", "set_id", "family", "lens", "state", "reviewer", "review_claim", "assigned_at", "posted_at", "verdict", "waive_reason"},
		"finding":        {"ticket", "claim", "round", "finding", "severity", "state", "evidence", "reason", "touches_spec"},
		"taste":          {"id", "at", "item", "fork", "pick", "why", "rule"},
		"message":        {"id", "at", "sender", "recipient", "ticket", "body", "reply_to", "expect_by", "read_at", "reminded_at", "urgent"},
		"outbox":         {"id", "agent", "text", "needs_worktree", "created_at", "delivered_at", "attempts"},
		"log":            {"id", "at", "rid", "actor", "command", "ticket", "claim", "kind", "result", "detail"},
		"agent":          {"name", "family", "config_sha", "desired", "stop_for", "handle", "spawn_gen", "spawned_at", "restarts", "last_state", "last_state_at", "last_hook", "last_hook_at", "last_hook_cwd", "nudged_at", "change_pending"},
		"kv":             {"key", "value"},
	}
	tables, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var name string
		if err := tables.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := tables.Err(); err != nil {
		t.Fatal(err)
	}
	tables.Close()
	got := make(map[string][]string)
	for _, name := range names {
		rows, err := db.Query(`PRAGMA table_info("` + name + `")`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var cid, notnull, pk int
			var column, typ string
			var defaultValue any
			if err := rows.Scan(&cid, &column, &typ, &notnull, &defaultValue, &pk); err != nil {
				t.Fatal(err)
			}
			got[name] = append(got[name], column)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	for table, columns := range want {
		for _, column := range columns {
			if !slices.Contains(got[table], column) {
				t.Errorf("base column %s.%s missing from %v", table, column, got[table])
			}
		}
	}
	var version string
	if err := db.QueryRow("SELECT value FROM kv WHERE key = 'schema_version'").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != strconv.Itoa(ExpectedVersion()) {
		t.Fatalf("schema version = %q; want %d", version, ExpectedVersion())
	}
}

func TestEmbeddedMigrations(t *testing.T) {
	names, err := fs.Glob(Migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range names {
		if want := fmt.Sprintf("migrations/%03d.sql", i+1); name != want {
			t.Errorf("migration=%s want=%s", name, want)
		}
	}
	if ExpectedVersion() != 1+len(names) {
		t.Fatalf("expected version=%d want=%d", ExpectedVersion(), 1+len(names))
	}
}

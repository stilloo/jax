package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func fixture(t *testing.T) (*Store, string) {
	t.Helper()
	t.Setenv("JAX_HOME", t.TempDir())
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	s, err := Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, repo
}
func scalar(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}
func TestOpenPathsAndVersions(t *testing.T) {
	s, repo := fixture(t)
	common := git(t, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	hash := sha256.Sum256([]byte(common))
	want := fmt.Sprintf("repo-%x", hash[:4])
	if s.Key != want || s.RepoPath != common || s.Path != filepath.Join(s.Home, "stores", want, "jax.db") {
		t.Fatalf("store paths: %+v", s)
	}
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='repo_path'"); got != common {
		t.Fatalf("repo_path=%s", got)
	}
	if got := scalar(t, s.DB, "PRAGMA journal_mode"); got != "wal" {
		t.Fatalf("journal mode=%s", got)
	}
	if got := scalar(t, s.DB, "PRAGMA busy_timeout"); got != "5000" {
		t.Fatalf("busy timeout=%s", got)
	}
	git(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", "initial")
	worktree := filepath.Join(t.TempDir(), "other")
	git(t, repo, "worktree", "add", "-qb", "other", worktree)
	linked, err := Open(worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer linked.Close()
	if linked.Key != s.Key || linked.Path != s.Path {
		t.Fatalf("linked worktree has different store: %+v", linked)
	}
	for _, version := range []string{"0", "2"} {
		if _, err := s.DB.Exec("UPDATE kv SET value=? WHERE key='schema_version'", version); err != nil {
			t.Fatal(err)
		}
		opened, err := Open(repo)
		if version == "0" {
			if err == nil || !strings.Contains(err.Error(), "schema version 0") || !strings.Contains(err.Error(), "expected 1") {
				t.Fatalf("older schema: %v", err)
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			opened.Close()
		}
	}
	if _, err := s.DB.Exec("UPDATE kv SET value='different' WHERE key='repo_path'"); err != nil {
		t.Fatal(err)
	}
	if opened, err := Open(repo); err == nil || !strings.Contains(err.Error(), "repo_path mismatch") {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("repo_path mismatch error = %v", err)
	}
}
func TestHomeDefault(t *testing.T) {
	t.Setenv("JAX_HOME", "")
	t.Setenv("HOME", t.TempDir())
	got, err := Home()
	if err != nil || got != filepath.Join(os.Getenv("HOME"), ".jax") {
		t.Fatalf("Home=%s, %v", got, err)
	}
}
func TestNewStoreMigrations(t *testing.T) {
	s, repo := fixture(t)
	s.Close()
	if err := os.Remove(s.Path); err != nil {
		t.Fatal(err)
	}
	migrations := os.DirFS("testdata/success")
	migrated, err := open(repo, migrations)
	if err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, migrated.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "3" {
		t.Fatalf("version=%s", got)
	}
	if got := scalar(t, migrated.DB, "SELECT note FROM extra"); got != "kept" {
		t.Fatalf("migration data=%s", got)
	}
	migrated.Close()
	if err := os.Remove(s.Path); err != nil {
		t.Fatal(err)
	}
	failed := os.DirFS("testdata/failure")
	if opened, err := open(repo, failed); err == nil {
		opened.Close()
		t.Fatal("accepted invalid migration guard")
	} else {
		var sqliteErr interface{ Code() int }
		if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 275 {
			t.Fatalf("want SQLITE_CONSTRAINT_CHECK, got %v", err)
		}
	}
	db, err := sql.Open("sqlite", s.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := scalar(t, db, "SELECT value FROM kv WHERE key='schema_version'"); got != "3" {
		t.Fatalf("failed migration changed version: %s", got)
	}
	if got := scalar(t, db, "SELECT count(*) FROM sqlite_master WHERE name='should_rollback'"); got != "0" {
		t.Fatalf("failed migration left table: %s", got)
	}
	if opened, err := open(repo, failed); err == nil || !strings.Contains(err.Error(), "schema version 3") || !strings.Contains(err.Error(), "expected 4") {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("incomplete store error = %v", err)
	}
	if _, err := fs.Stat(failed, "migrations/003.sql"); err != nil {
		t.Fatal(err)
	}
}
func TestExitCodes(t *testing.T) {
	cases := []struct {
		err  error
		code int
	}{{nil, 0}, {Rejected{"no"}, 3}, {NotFound{"T-1"}, 4}, {Busy{}, 1}, {Retry{}, 1}, {errors.New("other"), 1}, {fmt.Errorf("wrapped: %w", Rejected{"no"}), 3}, {&Rejected{"no"}, 3}, {&NotFound{"T-1"}, 4}}
	for _, tc := range cases {
		if got := ExitCode(tc.err); got != tc.code {
			t.Errorf("%v => %d; want %d", tc.err, got, tc.code)
		}
	}
	if (Busy{}).Error() != "store busy, retry" || (Retry{}).Error() != "retry" {
		t.Fatal("retry messages changed")
	}
}
func TestWritersSerialize(t *testing.T) {
	if os.Getenv("JAX_TEST_WRITER") == "1" {
		db, err := sql.Open("sqlite", os.Getenv("JAX_TEST_DSN"))
		if err != nil {
			os.Exit(2)
		}
		if _, err := os.Stat(os.Getenv("JAX_TEST_LOCK_SIGNAL")); err != nil {
			os.Exit(2)
		}
		s := &Store{DB: db}
		if err := os.WriteFile(os.Getenv("JAX_TEST_SIGNAL"), nil, 0600); err != nil {
			os.Exit(2)
		}
		_, err = s.Write(context.Background(), Request{Actor: "child", Command: "test"}, func(tx *Tx) (string, error) {
			_, err := tx.ExecContext(context.Background(), "INSERT INTO kv(key,value) VALUES('child','written')")
			return "applied", err
		})
		if err == nil {
			os.Exit(0)
		}
		var busy Busy
		if errors.As(err, &busy) && err.Error() == "store busy, retry" {
			os.Exit(1)
		}
		os.Exit(2)
	}
	s, _ := fixture(t)
	ctx := context.Background()
	for _, busy := range []bool{false, true} {
		conn, err := s.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		defer conn.ExecContext(context.Background(), "ROLLBACK")
		if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		signal := filepath.Join(t.TempDir(), "started")
		lockSignal := filepath.Join(t.TempDir(), "locked")
		if err := os.WriteFile(lockSignal, nil, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestWritersSerialize$")
		cmd.Env = append(os.Environ(), "JAX_TEST_WRITER=1", "JAX_TEST_DSN="+dsn(s.Path), "JAX_TEST_SIGNAL="+signal, "JAX_TEST_LOCK_SIGNAL="+lockSignal)
		start := time.Now()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer cmd.Process.Kill()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, err := os.Stat(signal); err == nil {
				break
			}
			if time.Now().After(deadline) {
				cmd.Process.Kill()
				t.Fatal("writer did not start")
			}
			time.Sleep(5 * time.Millisecond)
		}
		select {
		case err := <-done:
			t.Fatalf("writer did not wait: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
		if !busy {
			if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case err := <-done:
			if busy {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 {
					t.Fatalf("busy child: %v", err)
				}
				if time.Since(start) < 5*time.Second {
					t.Fatal("busy timeout returned early")
				}
			} else if err != nil {
				t.Fatal(err)
			}
		case <-time.After(6 * time.Second):
			cmd.Process.Kill()
			t.Fatal("writer timeout")
		}
		if busy {
			conn.ExecContext(ctx, "ROLLBACK")
		}
		conn.Close()
		want := "1"
		if busy {
			want = "0"
		}
		if got := scalar(t, s.DB, "SELECT count(*) FROM kv WHERE key='child'"); got != want {
			t.Fatalf("child rows=%s want %s", got, want)
		}
		if got := scalar(t, s.DB, "SELECT count(*) FROM log WHERE actor='child'"); got != want {
			t.Fatalf("child log rows=%s want %s", got, want)
		}
		s.DB.Exec("DELETE FROM kv WHERE key='child'")
		s.DB.Exec("DELETE FROM log")
	}
}

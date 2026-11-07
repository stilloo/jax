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
	"sync"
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
	for _, version := range []int{ExpectedVersion() - 1, ExpectedVersion() + 1} {
		if _, err := s.DB.Exec("UPDATE kv SET value=? WHERE key='schema_version'", version); err != nil {
			t.Fatal(err)
		}
		opened, err := Open(repo)
		if version < ExpectedVersion() {
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("store is version %d", version)) || !strings.Contains(err.Error(), fmt.Sprintf("binary expects %d", ExpectedVersion())) {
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
func TestConcurrentNewStoreOpen(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	for iteration := 0; iteration < 30; iteration++ {
		t.Setenv("JAX_HOME", t.TempDir())
		start := make(chan struct{})
		type opened struct {
			store *Store
			err   error
		}
		results := make(chan opened, 8)
		var workers sync.WaitGroup
		for i := 0; i < cap(results); i++ {
			workers.Add(1)
			go func() { defer workers.Done(); <-start; s, err := Open(repo); results <- opened{s, err} }()
		}
		close(start)
		workers.Wait()
		close(results)
		var path, key string
		for result := range results {
			if result.err != nil {
				t.Errorf("iteration %d: concurrent open: %v", iteration, result.err)
				continue
			}
			s := result.store
			if path == "" {
				path, key = s.Path, s.Key
			}
			if s.Path != path || s.Key != key {
				t.Errorf("iteration %d: stores disagree: %s/%s vs %s/%s", iteration, s.Path, s.Key, path, key)
			}
			if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != fmt.Sprint(ExpectedVersion()) {
				t.Errorf("version=%s", got)
			}
			if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='repo_path'"); got != s.RepoPath {
				t.Errorf("repo_path=%s", got)
			}
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		}
	}
}
func TestIncompleteStore(t *testing.T) {
	s, repo := fixture(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	opened, err := Open(repo)
	if opened != nil {
		opened.Close()
	}
	want := "store incomplete: delete " + s.Path + " and run again"
	if err == nil || err.Error() != want {
		t.Fatalf("error=%v; want %s", err, want)
	}
}

type pausedMigrations struct {
	fs.FS
	ready, resume chan struct{}
}

func (m pausedMigrations) ReadFile(name string) ([]byte, error) {
	if name == "migrations/002.sql" {
		close(m.ready)
		<-m.resume
	}
	return fs.ReadFile(m.FS, name)
}

func TestPublishOnlyCompleteStore(t *testing.T) {
	s, repo := fixture(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.Path); err != nil {
		t.Fatal(err)
	}
	migrations := pausedMigrations{os.DirFS("testdata/success"), make(chan struct{}), make(chan struct{})}
	release := sync.OnceFunc(func() { close(migrations.resume) })
	defer release()
	type opened struct {
		store *Store
		err   error
	}
	done := make(chan opened, 1)
	go func() {
		s, err := open(repo, migrations)
		if s != nil {
			defer s.Close()
		}
		done <- opened{s, err}
	}()
	select {
	case <-migrations.ready:
	case result := <-done:
		if result.store != nil {
			result.store.Close()
		}
		t.Fatalf("candidate returned before migrations completed: %v", result.err)
	case <-time.After(2 * time.Second):
		t.Fatal("migration did not pause")
	}
	if _, err := os.Stat(s.Path); !os.IsNotExist(err) {
		t.Fatalf("incomplete candidate published: %v", err)
	}
	orphan := filepath.Join(filepath.Dir(s.Path), ".jax-interrupted.db")
	if err := os.WriteFile(orphan, nil, 0600); err != nil {
		t.Fatal(err)
	}
	winner, err := open(repo, os.DirFS("testdata/success"))
	if err != nil {
		t.Fatal(err)
	}
	defer winner.Close()
	if got := scalar(t, winner.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "3" {
		t.Fatalf("published version=%s", got)
	}
	if got := scalar(t, winner.DB, "SELECT note FROM extra"); got != "kept" {
		t.Fatalf("published data=%s", got)
	}
	release()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		defer result.store.Close()
		if result.store.Path != winner.Path || result.store.Key != winner.Key {
			t.Fatal("creator did not open the existing winner")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("creator did not finish")
	}
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(s.Path), ".jax-*.db*"))
	if err != nil || len(temps) != 1 || temps[0] != orphan {
		t.Fatalf("temporary files=%v, %v", temps, err)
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
		t.Fatal("published invalid migrations")
	}
	if _, err := os.Stat(s.Path); !os.IsNotExist(err) {
		t.Fatalf("failed candidate was published: %v", err)
	}
	candidate := filepath.Join(t.TempDir(), "candidate.db")
	db, err := sql.Open("sqlite", dsn(candidate))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = create(context.Background(), db, s.RepoPath, failed)
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 275 {
		t.Fatalf("want SQLITE_CONSTRAINT_CHECK, got %v", err)
	}
	if got := scalar(t, db, "SELECT value FROM kv WHERE key='schema_version'"); got != "3" {
		t.Fatalf("failed migration changed version: %s", got)
	}
	if got := scalar(t, db, "SELECT count(*) FROM sqlite_master WHERE name='should_rollback'"); got != "0" {
		t.Fatalf("failed migration left table: %s", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(candidate, s.Path); err != nil {
		t.Fatal(err)
	}
	if opened, err := open(repo, failed); err == nil || !strings.Contains(err.Error(), "store is version 3") || !strings.Contains(err.Error(), "binary expects 4") {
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
			if err := os.WriteFile(os.Getenv("JAX_TEST_CALLBACK_SIGNAL"), nil, 0600); err != nil {
				return "", err
			}
			var version string
			if err := tx.QueryRow("SELECT value FROM kv WHERE key='schema_version'").Scan(&version); err != nil {
				return "", err
			}
			_, err := tx.Exec("INSERT INTO kv(key,value) VALUES('child','written')")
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
		callbackSignal := filepath.Join(t.TempDir(), "callback")
		if err := os.WriteFile(lockSignal, nil, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestWritersSerialize$")
		cmd.Env = append(os.Environ(), "JAX_TEST_WRITER=1", "JAX_TEST_DSN="+dsn(s.Path), "JAX_TEST_SIGNAL="+signal, "JAX_TEST_LOCK_SIGNAL="+lockSignal, "JAX_TEST_CALLBACK_SIGNAL="+callbackSignal)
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
		if _, err := os.Stat(callbackSignal); !os.IsNotExist(err) {
			t.Fatal("writer entered callback before BEGIN IMMEDIATE acquired the lock")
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
		if _, err := os.Stat(callbackSignal); busy && !os.IsNotExist(err) || !busy && err != nil {
			t.Fatalf("callback signal (busy=%v): %v", busy, err)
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

func TestOpenAgentPaths(t *testing.T) {
	s, _ := fixture(t)
	for _, kind := range []string{"homes", "worktrees"} {
		cwd := filepath.Join(s.Home, kind, s.Key, "agent", "nested")
		if err := os.MkdirAll(cwd, 0700); err != nil {
			t.Fatal(err)
		}
		opened, err := Open(cwd)
		if err != nil {
			t.Fatal(err)
		}
		if opened.Path != s.Path || opened.RepoPath != s.RepoPath || opened.Key != s.Key {
			t.Fatalf("%s opened wrong store: %+v", kind, opened)
		}
		opened.Close()
	}
	cwd := filepath.Join(s.Home, "homes", "missing", "agent")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	if opened, err := Open(cwd); err == nil {
		opened.Close()
		t.Fatal("missing store was created from an agent home")
	}
	if _, err := os.Stat(filepath.Join(s.Home, "stores", "missing", "jax.db")); !os.IsNotExist(err) {
		t.Fatalf("missing store path: %v", err)
	}
}

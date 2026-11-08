package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/stilloo/jax/internal/clock"
	_ "modernc.org/sqlite"
)

type Store struct {
	DB                        *sql.DB
	Home, Key, RepoPath, Path string
	Clock                     clock.Clock
}

func Home() (string, error) {
	if home := os.Getenv("JAX_HOME"); home != "" {
		return filepath.Abs(home)
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".jax"), err
}
func dsn(path string) string { return dsnBusy(path, 5000) }
func dsnBusy(path string, busy int) string {
	u := url.URL{Scheme: "file", Path: path}
	return u.String() + "?_pragma=busy_timeout(" + strconv.Itoa(busy) + ")&_pragma=journal_mode(WAL)"
}

// RelativeWithin returns a relative path inside root, including ".", or "" outside it.
func RelativeWithin(root, path string) string {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return rel
}
func Open(repoDir string) (*Store, error)         { return open(repoDir, Migrations) }
func OpenExisting(repoDir string) (*Store, error) { return open(repoDir, Migrations, true) }
func open(repoDir string, migrations fs.FS, existing ...bool) (*Store, error) {
	if _, err := migrationNames(migrations); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	home, err := Home()
	if err != nil {
		return nil, err
	}
	cwd, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, err
	}
	for _, kind := range []string{"homes", "worktrees"} {
		if rel := RelativeWithin(filepath.Join(home, kind), cwd); rel != "" && rel != "." {
			key := strings.Split(rel, string(filepath.Separator))[0]
			return openExisting(ctx, home, key, "", migrations, 5000)
		}
	}
	output, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return nil, fmt.Errorf("resolve git common directory: %w", err)
	}
	common := filepath.Clean(strings.TrimSpace(string(output)))
	key := repoKey(common)
	path := filepath.Join(home, "stores", key, "jax.db")
	if len(existing) > 0 && existing[0] {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return nil, NotFound{What: "store"}
		}
		return openExisting(ctx, home, key, common, migrations, 5000)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if _, err = os.Stat(path); os.IsNotExist(err) {
		err = publish(ctx, path, common, migrations)
	}
	if err != nil {
		return nil, err
	}
	return openExisting(ctx, home, key, common, migrations, 5000)
}
func repoKey(common string) string {
	base := common
	if filepath.Base(base) == ".git" {
		base = filepath.Dir(base)
	}
	hash := sha256.Sum256([]byte(common))
	return fmt.Sprintf("%s-%x", filepath.Base(base), hash[:4])
}

// OpenHook opens only an existing managed store with a short SQLite wait.
func OpenHook(ctx context.Context, dir string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := migrationNames(Migrations); err != nil {
		return nil, err
	}
	home, err := Home()
	if err != nil {
		return nil, err
	}
	cwd, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, err
	}
	for _, kind := range []string{"homes", "worktrees"} {
		rel := RelativeWithin(filepath.Join(home, kind), cwd)
		parts := strings.Split(rel, string(filepath.Separator))
		if rel != "" && rel != "." && len(parts) >= 2 {
			return openExisting(ctx, home, parts[0], "", Migrations, 500)
		}
	}
	return nil, fmt.Errorf("hook cwd is outside managed homes/worktrees: %s", dir)
}
func openExisting(ctx context.Context, home, key, common string, migrations fs.FS, busy int) (*Store, error) {
	path := filepath.Join(home, "stores", key, "jax.db")
	db, err := sql.Open("sqlite", dsnBusy(path, busy)+"&mode=rw")
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db, Home: home, Key: key, RepoPath: common, Path: path, Clock: clock.Real{}}
	if err = s.check(ctx, expectedVersion(migrations)); err != nil {
		db.Close()
		return nil, databaseError(err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

// publish exposes only a complete, closed database, keeping an existing winner.
func publish(ctx context.Context, path, repoPath string, migrations fs.FS) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".jax-*.db")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp)
	defer os.Remove(temp + "-wal")
	defer os.Remove(temp + "-shm")
	if err := file.Close(); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn(temp))
	if err != nil {
		return err
	}
	if err := errors.Join(create(ctx, db, repoPath, migrations), db.Close()); err != nil {
		return databaseError(err)
	}
	if err := os.Link(temp, path); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

func (s *Store) check(ctx context.Context, expected int) error {
	var tables int
	if err := s.DB.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='kv'").Scan(&tables); err != nil {
		return err
	}
	if tables == 0 {
		return fmt.Errorf("store incomplete: delete %s and run again", s.Path)
	}
	var path, version string
	if err := s.DB.QueryRowContext(ctx, "SELECT value FROM kv WHERE key='repo_path'").Scan(&path); err != nil {
		return err
	}
	if s.RepoPath == "" {
		if !filepath.IsAbs(path) || repoKey(path) != s.Key {
			return fmt.Errorf("repo_path mismatch for store %s: %q", s.Key, path)
		}
		s.RepoPath = path
	}
	if path != s.RepoPath {
		return fmt.Errorf("repo_path mismatch: stored %q, current %q", path, s.RepoPath)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT value FROM kv WHERE key='schema_version'").Scan(&version); err != nil {
		return err
	}
	n, err := strconv.Atoi(version)
	if err != nil {
		return fmt.Errorf("invalid schema version %q: %w", version, err)
	}
	if n < expected {
		action := fmt.Sprintf("apply internal/store/migrations/%03d.sql by hand", n)
		if n < 1 {
			action = fmt.Sprintf("store incomplete: delete %s and run again", s.Path)
		}
		return fmt.Errorf("store is version %d, binary expects %d: %s", n, expected, action)
	}
	return nil
}
func create(ctx context.Context, db *sql.DB, repoPath string, migrations fs.FS) error {
	names, err := migrationNames(migrations)
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, Schema); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, "INSERT INTO kv(key,value) VALUES('repo_path',?)", repoPath); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	for _, name := range names {
		data, err := fs.ReadFile(migrations, name)
		if err != nil {
			return err
		}
		var lines []string
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(line, ".") {
				lines = append(lines, line)
			}
		}
		if _, err = conn.ExecContext(ctx, strings.Join(lines, "\n")); err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

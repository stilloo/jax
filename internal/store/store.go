package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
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
func dsn(path string) string {
	u := url.URL{Scheme: "file", Path: path}
	return u.String() + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
}
func Open(repoDir string) (*Store, error) { return open(repoDir, Migrations) }
func open(repoDir string, migrations fs.FS) (*Store, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return nil, fmt.Errorf("resolve git common directory: %w", err)
	}
	common := filepath.Clean(strings.TrimSpace(string(output)))
	home, err := Home()
	if err != nil {
		return nil, err
	}
	base := common
	if filepath.Base(base) == ".git" {
		base = filepath.Dir(base)
	}
	hash := sha256.Sum256([]byte(common))
	key := fmt.Sprintf("%s-%x", filepath.Base(base), hash[:4])
	path := filepath.Join(home, "stores", key, "jax.db")
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	fresh := err == nil
	if fresh {
		file.Close()
	} else if !os.IsExist(err) {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db, Home: home, Key: key, RepoPath: common, Path: path, Clock: clock.Real{}}
	if fresh {
		err = create(ctx, db, common, migrations)
	}
	if err == nil {
		err = s.check(ctx, 1+len(migrationNames(migrations)))
	}
	if err != nil {
		db.Close()
		return nil, databaseError(err)
	}
	return s, nil
}
func (s *Store) Close() error { return s.DB.Close() }
func (s *Store) check(ctx context.Context, expected int) error {
	var path, version string
	if err := s.DB.QueryRowContext(ctx, "SELECT value FROM kv WHERE key='repo_path'").Scan(&path); err != nil {
		return err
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
		return fmt.Errorf("schema version %d is older than expected %d", n, expected)
	}
	return nil
}
func create(ctx context.Context, db *sql.DB, repoPath string, migrations fs.FS) error {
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
	for _, name := range migrationNames(migrations) {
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

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const nullableMigration = `.bail on
.timeout 10000
BEGIN IMMEDIATE;
CREATE TEMP TABLE g (ok INTEGER CHECK (ok = 1));
INSERT INTO g SELECT value = '1' FROM kv WHERE key = 'schema_version';
ALTER TABLE ticket ADD COLUMN migration_note TEXT;
UPDATE kv SET value = '2' WHERE key = 'schema_version';
DROP TABLE g;
COMMIT;
`

func migrationFixture(t *testing.T) string {
	t.Helper()
	t.Setenv("JAX_HOME", t.TempDir())
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	return repo
}
func oneMigration() fs.FS {
	return fstest.MapFS{"migrations/001.sql": &fstest.MapFile{Data: []byte(nullableMigration)}}
}
func TestMigrationNamesAtStartup(t *testing.T) {
	for _, name := range []string{"003.sql", "000.sql", "1.sql", "001-extra.sql"} {
		t.Run(name, func(t *testing.T) {
			repo := migrationFixture(t)
			files := fstest.MapFS{"migrations/001.sql": &fstest.MapFile{Data: []byte(nullableMigration)}}
			files["migrations/"+name] = &fstest.MapFile{Data: []byte(nullableMigration)}
			if s, err := open(repo, files); err == nil || !strings.Contains(err.Error(), "invalid migration") || !strings.Contains(err.Error(), name) {
				if s != nil {
					s.Close()
				}
				t.Fatalf("invalid migration set %s: %v", name, err)
			}
			home, err := Home()
			if err != nil {
				t.Fatal(err)
			}
			if paths, err := filepath.Glob(filepath.Join(home, "stores", "*", "jax.db")); err != nil || len(paths) != 0 {
				t.Fatalf("invalid set published a store: %v, %v", paths, err)
			}
		})
	}
}
func TestNullableMigrationAndGuard(t *testing.T) {
	repo := migrationFixture(t)
	s, err := open(repo, oneMigration())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "2" {
		t.Fatalf("version=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT type||'/'||\"notnull\" FROM pragma_table_info('ticket') WHERE name='migration_note'"); got != "TEXT/0" {
		t.Fatalf("nullable column=%s", got)
	}
	if _, err := s.DB.Exec("INSERT INTO ticket(id,title,body,epoch,owns,status,spec_read,updated_at) VALUES('T-1','test','body',1,'[]','open',1,'now')"); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, s.DB, "SELECT migration_note IS NULL FROM ticket WHERE id='T-1'"); got != "1" {
		t.Fatalf("new nullable column default=%s", got)
	}
	before := scalar(t, s.DB, "SELECT group_concat(sql,';') FROM (SELECT sql FROM sqlite_master ORDER BY type,name)")
	conn, err := s.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	var lines []string
	for _, line := range strings.Split(nullableMigration, "\n") {
		if !strings.HasPrefix(line, ".") {
			lines = append(lines, line)
		}
	}
	_, err = conn.ExecContext(context.Background(), strings.Join(lines, "\n"))
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 275 {
		t.Fatalf("manual reapply must fail SQLITE_CONSTRAINT_CHECK (275): %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "2" {
		t.Fatalf("guard changed version=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT group_concat(sql,';') FROM (SELECT sql FROM sqlite_master ORDER BY type,name)"); got != before {
		t.Fatal("reapplying changed schema")
	}
	if got := scalar(t, s.DB, "SELECT id||'/'||title||'/'||(migration_note IS NULL) FROM ticket"); got != "T-1/test/1" {
		t.Fatalf("reapplying changed data=%s", got)
	}
}
func TestExistingStoreRequiresManualMigration(t *testing.T) {
	repo := migrationFixture(t)
	s, err := open(repo, fstest.MapFS{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := "store is version 1, binary expects 2: apply internal/store/migrations/001.sql by hand"
	for i := 0; i < 2; i++ {
		opened, err := open(repo, oneMigration())
		if opened != nil {
			opened.Close()
		}
		if err == nil || err.Error() != want {
			t.Fatalf("old store open=%v want=%s", err, want)
		}
		if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "1" {
			t.Fatalf("binary migrated existing store=%s", got)
		}
		if got := scalar(t, s.DB, "SELECT count(*) FROM pragma_table_info('ticket') WHERE name='migration_note'"); got != "0" {
			t.Fatal("binary applied migration at open")
		}
	}
	if _, err := s.DB.Exec("UPDATE kv SET value='3' WHERE key='schema_version'"); err != nil {
		t.Fatal(err)
	}
	newer, err := open(repo, oneMigration())
	if err != nil {
		t.Fatalf("newer store refused: %v", err)
	}
	newer.Close()
}

func TestManualMigrationAddsReviewTables(t *testing.T) {
	repo := migrationFixture(t)
	files := fstest.MapFS{}
	for _, name := range []string{"migrations/001.sql", "migrations/002.sql"} {
		data, err := fs.ReadFile(Migrations, name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = &fstest.MapFile{Data: data}
	}
	s, err := open(repo, fstest.MapFS{"migrations/001.sql": files["migrations/001.sql"]})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "2" {
		t.Fatalf("version=%s", got)
	}
	want := "store is version 2, binary expects 3: apply internal/store/migrations/002.sql by hand"
	opened, err := open(repo, files)
	if opened != nil {
		opened.Close()
	}
	if err == nil || err.Error() != want {
		t.Fatalf("old store open=%v want=%s", err, want)
	}
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "2" {
		t.Fatalf("binary migrated existing store=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('review_set','review_request')"); got != "0" {
		t.Fatal("binary created review tables at open")
	}
	conn, err := s.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	var lines []string
	for _, line := range strings.Split(string(files["migrations/002.sql"].Data), "\n") {
		if !strings.HasPrefix(line, ".") {
			lines = append(lines, line)
		}
	}
	if _, err := conn.ExecContext(context.Background(), strings.Join(lines, "\n")); err != nil {
		t.Fatal(err)
	}
	migrated, err := open(repo, files)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if got := scalar(t, migrated.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "3" {
		t.Fatalf("manual migration version=%s", got)
	}
	if _, err := migrated.DB.Exec("INSERT INTO review_set(id,subject,idea,round,head_sha,per_family,requested_by,requested_at) VALUES('RS-1','T-1','test',1,'head',1,'author','now')"); err != nil {
		t.Fatal(err)
	}
	if _, err := migrated.DB.Exec("INSERT INTO review_request(id,set_id,family) VALUES('RV-1','RS-1','reviewer')"); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, migrated.DB, "SELECT s.state||'/'||r.state||'/'||r.review_claim FROM review_set s JOIN review_request r ON r.set_id=s.id"); got != "open/queued/0" {
		t.Fatalf("review defaults=%s", got)
	}
}

func TestReviewMigrationGuardPreservesStore(t *testing.T) {
	repo := migrationFixture(t)
	s, err := open(repo, Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB.Exec("INSERT INTO review_set(id,subject,idea,round,head_sha,per_family,requested_by,requested_at) VALUES('RS-1','T-1','test',1,'head',1,'author','now')"); err != nil {
		t.Fatal(err)
	}
	before := scalar(t, s.DB, "SELECT group_concat(sql,';') FROM (SELECT sql FROM sqlite_master ORDER BY type,name)")
	data, err := fs.ReadFile(Migrations, "migrations/002.sql")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := s.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, ".") {
			lines = append(lines, line)
		}
	}
	_, err = conn.ExecContext(context.Background(), strings.Join(lines, "\n"))
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 275 {
		t.Fatalf("manual reapply must fail SQLITE_CONSTRAINT_CHECK (275): %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "4" {
		t.Fatalf("guard changed version=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT group_concat(sql,';') FROM (SELECT sql FROM sqlite_master ORDER BY type,name)"); got != before {
		t.Fatal("reapplying changed schema")
	}
	if got := scalar(t, s.DB, "SELECT id||'/'||subject||'/'||state FROM review_set"); got != "RS-1/T-1/open" {
		t.Fatalf("reapplying changed data=%s", got)
	}
}

func TestManualMigrationAddsCoordinationColumns(t *testing.T) {
	repo := migrationFixture(t)
	files := fstest.MapFS{}
	for _, name := range []string{"migrations/001.sql", "migrations/002.sql"} {
		data, err := fs.ReadFile(Migrations, name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = &fstest.MapFile{Data: data}
	}
	s, err := open(repo, files)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "3" {
		t.Fatalf("version=%s", got)
	}
	if _, err := s.DB.Exec(`INSERT INTO ticket(
		id,title,body,epoch,owns,deps,size,external_id,status,owner,claim,spec_read,
		done_pr,done_head_sha,done_spec_version,done_family,active_s,rev,started_at,updated_at,done_ref)
		VALUES('T-1','test','body',2,'["S-1"]','["T-2"]','s','external','done','worker',3,2,
		7,'head',2,'family',42,5,'start','now','branch');
		INSERT INTO message(id,at,sender,recipient,ticket,body,reply_to,expect_by,read_at,reminded_at)
		VALUES('M-1','now','worker','reviewer','T-1','review please','M-0','later','read','reminded')`); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		`SELECT json_array(id,title,body,epoch,owns,deps,size,external_id,status,owner,claim,spec_read,
			done_pr,done_head_sha,done_spec_version,done_family,active_s,rev,started_at,updated_at,done_ref) FROM ticket`,
		`SELECT json_array(id,at,sender,recipient,ticket,body,reply_to,expect_by,read_at,reminded_at) FROM message`,
	}
	before := make([]string, len(queries))
	for i, query := range queries {
		before[i] = scalar(t, s.DB, query)
	}
	schemaBefore := scalar(t, s.DB, "SELECT group_concat(sql,';') FROM (SELECT sql FROM sqlite_master ORDER BY type,name)")
	want := "store is version 3, binary expects 4: apply internal/store/migrations/003.sql by hand"
	opened, err := open(repo, Migrations)
	if opened != nil {
		opened.Close()
	}
	if err == nil || err.Error() != want {
		t.Fatalf("old store open=%v want=%s", err, want)
	}
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "3" {
		t.Fatalf("binary migrated existing store=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT group_concat(sql,';') FROM (SELECT sql FROM sqlite_master ORDER BY type,name)"); got != schemaBefore {
		t.Fatal("binary changed schema at open")
	}
	data, err := fs.ReadFile(Migrations, "migrations/003.sql")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := s.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, ".") {
			lines = append(lines, line)
		}
	}
	if _, err := conn.ExecContext(context.Background(), strings.Join(lines, "\n")); err != nil {
		t.Fatal(err)
	}
	var guards int
	if err := conn.QueryRowContext(context.Background(), "SELECT count(*) FROM temp.sqlite_master WHERE name='g'").Scan(&guards); err != nil {
		t.Fatal(err)
	}
	if guards != 0 {
		t.Fatalf("migration left %d temporary guard tables", guards)
	}
	migrated, err := open(repo, Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if got := scalar(t, migrated.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "4" {
		t.Fatalf("manual migration version=%s", got)
	}
	for i, query := range queries {
		if got := scalar(t, migrated.DB, query); got != before[i] {
			t.Fatalf("migration changed existing row: %s = %s want=%s", query, got, before[i])
		}
	}
	if got := scalar(t, migrated.DB, `SELECT type||'/'||"notnull"||'/'||(dflt_value IS NULL) FROM pragma_table_info('ticket') WHERE name='added_by'`); got != "TEXT/0/1" {
		t.Fatalf("added_by definition=%s", got)
	}
	if got := scalar(t, migrated.DB, `SELECT type||'/'||"notnull"||'/'||dflt_value FROM pragma_table_info('message') WHERE name='urgent'`); got != "INTEGER/1/0" {
		t.Fatalf("urgent definition=%s", got)
	}
	if _, err := migrated.DB.Exec(`INSERT INTO ticket(id,title,body,epoch,owns,status,spec_read,updated_at)
		VALUES('T-2','new','body',2,'[]','open',2,'now');
		INSERT INTO message(id,at,sender,recipient,body) VALUES('M-2','now','reviewer','worker','received')`); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, migrated.DB, "SELECT count(*) FROM ticket WHERE added_by IS NULL"); got != "2" {
		t.Fatalf("existing and new ticket defaults=%s", got)
	}
	if got := scalar(t, migrated.DB, "SELECT count(*) FROM message WHERE urgent=0"); got != "2" {
		t.Fatalf("existing and new message defaults=%s", got)
	}
}

func TestCoordinationMigrationSQLiteCLI(t *testing.T) {
	sqlite3, err := exec.LookPath("sqlite3")
	if errors.Is(err, exec.ErrNotFound) {
		t.Skip("sqlite3 binary is missing")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("using sqlite3 at %s", sqlite3)
	data, err := fs.ReadFile(Migrations, "migrations/003.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{2, 3, 4} {
		t.Run(fmt.Sprintf("version%d", version), func(t *testing.T) {
			files := fstest.MapFS{}
			for i := 1; i < version; i++ {
				name := fmt.Sprintf("migrations/%03d.sql", i)
				data, err := fs.ReadFile(Migrations, name)
				if err != nil {
					t.Fatal(err)
				}
				files[name] = &fstest.MapFile{Data: data}
			}
			path := filepath.Join(t.TempDir(), "jax.db")
			db, err := sql.Open("sqlite", dsn(path))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := create(context.Background(), db, "/repo/.git", files); err != nil {
				t.Fatal(err)
			}
			if got := scalar(t, db, "SELECT value FROM kv WHERE key='schema_version'"); got != fmt.Sprint(version) {
				t.Fatalf("initial version=%s want=%d", got, version)
			}
			const schemaQuery = "SELECT group_concat(sql,';') FROM (SELECT sql FROM sqlite_master ORDER BY type,name)"
			before := scalar(t, db, schemaQuery)
			cmd := exec.Command(sqlite3, "-batch", "-init", os.DevNull, path)
			cmd.Stdin = strings.NewReader(string(data))
			output, err := cmd.CombinedOutput()
			if version == 3 {
				if err != nil {
					t.Fatalf("manual migration failed: %v: %s", err, output)
				}
				if got := scalar(t, db, "SELECT value FROM kv WHERE key='schema_version'"); got != "4" {
					t.Fatalf("manual migration version=%s", got)
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() <= 0 {
				t.Fatalf("guard must exit non-zero: %v: %s", err, output)
			}
			if got := scalar(t, db, "SELECT value FROM kv WHERE key='schema_version'"); got != fmt.Sprint(version) {
				t.Errorf("guard changed version=%s want=%d", got, version)
			}
			if got := scalar(t, db, schemaQuery); got != before {
				t.Error("guard changed schema")
			}
		})
	}
}

func TestCoordinationMigrationGuardPreservesStore(t *testing.T) {
	for _, version := range []int{2, 4} {
		t.Run(fmt.Sprintf("version%d", version), func(t *testing.T) {
			repo := migrationFixture(t)
			files := fstest.MapFS{}
			for i := 1; i < version; i++ {
				name := fmt.Sprintf("migrations/%03d.sql", i)
				data, err := fs.ReadFile(Migrations, name)
				if err != nil {
					t.Fatal(err)
				}
				files[name] = &fstest.MapFile{Data: data}
			}
			s, err := open(repo, files)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err := s.DB.Exec(`INSERT INTO ticket(id,title,body,epoch,owns,status,spec_read,updated_at)
				VALUES('T-1','test','body',1,'[]','open',1,'now');
				INSERT INTO message(id,at,sender,recipient,ticket,body)
				VALUES('M-1','now','worker','reviewer','T-1','review please')`); err != nil {
				t.Fatal(err)
			}
			queries := []string{
				"SELECT group_concat(sql,';') FROM (SELECT sql FROM sqlite_master ORDER BY type,name)",
				"SELECT json_group_array(json_array(key,value)) FROM (SELECT key,value FROM kv ORDER BY key)",
				"SELECT id||'/'||title||'/'||status FROM ticket",
				"SELECT id||'/'||ticket||'/'||body FROM message",
			}
			if version == 4 {
				if _, err := s.DB.Exec("UPDATE ticket SET added_by='scheduler'; UPDATE message SET urgent=1"); err != nil {
					t.Fatal(err)
				}
				queries = append(queries, "SELECT added_by FROM ticket", "SELECT urgent FROM message")
			}
			before := make([]string, len(queries))
			for i, query := range queries {
				before[i] = scalar(t, s.DB, query)
			}
			data, err := fs.ReadFile(Migrations, "migrations/003.sql")
			if err != nil {
				t.Fatal(err)
			}
			conn, err := s.DB.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			defer conn.ExecContext(context.Background(), "ROLLBACK")
			var lines []string
			for _, line := range strings.Split(string(data), "\n") {
				if !strings.HasPrefix(line, ".") {
					lines = append(lines, line)
				}
			}
			_, err = conn.ExecContext(context.Background(), strings.Join(lines, "\n"))
			var coded interface{ Code() int }
			if !errors.As(err, &coded) || coded.Code() != 275 {
				t.Fatalf("manual apply must fail SQLITE_CONSTRAINT_CHECK (275): %v", err)
			}
			if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			for i, query := range queries {
				if got := scalar(t, s.DB, query); got != before[i] {
					t.Fatalf("guard changed store: %s = %s want=%s", query, got, before[i])
				}
			}
		})
	}
}

func TestMigrationFailureRefusesPartialStore(t *testing.T) {
	repo := migrationFixture(t)
	path := filepath.Join(t.TempDir(), "partial.db")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files := fstest.MapFS{"migrations/001.sql": &fstest.MapFile{Data: []byte(strings.Replace(nullableMigration, "value = '1'", "value = '99'", 1))}}
	err = create(context.Background(), db, "/repo/.git", files)
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 275 {
		t.Fatalf("failed guard=%v", err)
	}
	if got := scalar(t, db, "SELECT value FROM kv WHERE key='schema_version'"); got != "1" {
		t.Fatalf("failed guard version=%s", got)
	}
	if got := scalar(t, db, "SELECT count(*) FROM pragma_table_info('ticket') WHERE name='migration_note'"); got != "0" {
		t.Fatal("failed migration changed schema")
	}
	partial := Store{DB: db, Path: path, RepoPath: "/repo/.git"}
	if err := partial.check(context.Background(), 2); err == nil {
		t.Fatal("partial store opened")
	}
	if opened, err := open(repo, files); err == nil {
		opened.Close()
		t.Fatal("failed migration opened a new store")
	}
}

func TestMigrationFilesystemSeam(t *testing.T) {
	repo := migrationFixture(t)
	previous := Migrations
	Migrations = oneMigration()
	t.Cleanup(func() { Migrations = previous })
	if ExpectedVersion() != 2 {
		t.Fatalf("expected version=%d", ExpectedVersion())
	}
	s, err := Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "2" {
		t.Fatalf("filesystem seam version=%s", got)
	}
	if got := scalar(t, s.DB, "SELECT count(*) FROM pragma_table_info('ticket') WHERE name='migration_note'"); got != "1" {
		t.Fatal("public Open did not use migration filesystem")
	}
}

func TestInvalidMigrationsRefuseExistingStore(t *testing.T) {
	repo := migrationFixture(t)
	s, err := open(repo, fstest.MapFS{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB.Exec("UPDATE kv SET value='99' WHERE key='schema_version'"); err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{
		"migrations/001.sql": &fstest.MapFile{Data: []byte(nullableMigration)},
		"migrations/003.sql": &fstest.MapFile{Data: []byte(nullableMigration)},
	}
	opened, err := open(repo, files)
	if opened != nil {
		opened.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "invalid migration migrations/003.sql") || !strings.Contains(err.Error(), "migrations/002.sql") {
		t.Fatalf("gap at startup: %v", err)
	}
	if got := scalar(t, s.DB, "SELECT value FROM kv WHERE key='schema_version'"); got != "99" {
		t.Fatal("invalid manifest changed existing store")
	}
}

func TestMigrationFilenameWidth(t *testing.T) {
	files := fstest.MapFS{}
	for i := 1; i <= 1000; i++ {
		files[fmt.Sprintf("migrations/%03d.sql", i)] = &fstest.MapFile{Data: []byte(nullableMigration)}
	}
	if _, err := migrationNames(files); err == nil || !strings.Contains(err.Error(), "1000.sql") {
		t.Fatalf("four-digit migration accepted: %v", err)
	}
}

type unreadableMigrations struct{ fs.FS }

func (unreadableMigrations) Glob(string) ([]string, error) { return nil, fs.ErrPermission }

func TestMigrationFilesystemFailure(t *testing.T) {
	repo := migrationFixture(t)
	s, err := open(repo, unreadableMigrations{fstest.MapFS{}})
	if s != nil {
		s.Close()
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("migration filesystem error=%v", err)
	}
}

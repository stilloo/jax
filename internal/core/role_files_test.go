package core

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/roles"
)

func TestRoleFileState(t *testing.T) {
	embedded, previous := []byte("new"), []byte("old")
	for _, tc := range []struct {
		name                   string
		copy, record, previous []byte
		edited, behind         bool
	}{
		{"current with record", embedded, embedded, previous, false, false},
		{"unedited behind", previous, previous, previous, false, true},
		{"edited behind", []byte("mine"), previous, previous, true, true},
		{"edited to current text", embedded, previous, previous, true, false},
		{"no record, current", embedded, nil, previous, false, false},
		{"no record, previous", previous, nil, previous, false, true},
		{"no record, other", []byte("mine"), nil, previous, true, true},
		{"no record, no previous", []byte("mine"), nil, nil, true, true},
	} {
		edited, behind := roleFileState(tc.copy, tc.record, embedded, tc.previous)
		if edited != tc.edited || behind != tc.behind {
			t.Errorf("%s: edited=%t behind=%t", tc.name, edited, behind)
		}
	}
}

func shipped(t *testing.T, name string) []byte {
	t.Helper()
	data, err := roles.Files.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestWriteRoleFilesRecordsAndRefreshes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "roles")
	if err := writeRoleFiles(dir); err != nil {
		t.Fatal(err)
	}
	for _, role := range roleNames {
		want := string(shipped(t, role+".md"))
		if readFile(t, filepath.Join(dir, role+".md")) != want || readFile(t, filepath.Join(dir, ".shipped", role+".md")) != want {
			t.Fatalf("first write of %s", role)
		}
	}

	// worker: copy and record hold an older shipped text, so the embedded text changed.
	writeFile(t, filepath.Join(dir, "worker.md"), []byte("older shipped"))
	writeFile(t, filepath.Join(dir, ".shipped", "worker.md"), []byte("older shipped"))
	// dispatcher: the user edited the copy.
	writeFile(t, filepath.Join(dir, "dispatcher.md"), []byte("my dispatcher"))
	writeFile(t, filepath.Join(dir, ".shipped", "dispatcher.md"), []byte("older shipped"))
	if err := writeRoleFiles(dir); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dir, "worker.md")) != string(shipped(t, "worker.md")) || readFile(t, filepath.Join(dir, ".shipped", "worker.md")) != string(shipped(t, "worker.md")) {
		t.Fatal("unedited copy not refreshed")
	}
	if readFile(t, filepath.Join(dir, "dispatcher.md")) != "my dispatcher" || readFile(t, filepath.Join(dir, ".shipped", "dispatcher.md")) != "older shipped" {
		t.Fatal("edited copy touched")
	}
	if got, err := editedRoles(dir); err != nil || strings.Join(got, ",") != "dispatcher" {
		t.Fatalf("edited roles=%v, %v", got, err)
	}
	// An edit that matches the current shipped text is not behind, so it is not listed.
	writeFile(t, filepath.Join(dir, "dispatcher.md"), shipped(t, "dispatcher.md"))
	if got, err := editedRoles(dir); err != nil || len(got) != 0 {
		t.Fatalf("edited roles=%v, %v", got, err)
	}
	// Deleting the record lets the next spawn adopt the copy again.
	if err := os.Remove(filepath.Join(dir, ".shipped", "dispatcher.md")); err != nil {
		t.Fatal(err)
	}
	if err := writeRoleFiles(dir); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dir, ".shipped", "dispatcher.md")) != string(shipped(t, "dispatcher.md")) {
		t.Fatal("record not rewritten")
	}
}

func TestWriteRoleFilesUpgradesStoreWithoutRecords(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "roles")
	writeFile(t, filepath.Join(dir, "worker.md"), shipped(t, "previous/worker.md"))
	writeFile(t, filepath.Join(dir, "dispatcher.md"), shipped(t, "dispatcher.md"))
	writeFile(t, filepath.Join(dir, "architect.md"), []byte("my architect"))
	if err := writeRoleFiles(dir); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"worker", "dispatcher"} {
		want := string(shipped(t, role+".md"))
		if readFile(t, filepath.Join(dir, role+".md")) != want || readFile(t, filepath.Join(dir, ".shipped", role+".md")) != want {
			t.Fatalf("%s not refreshed with a record", role)
		}
	}
	if readFile(t, filepath.Join(dir, "architect.md")) != "my architect" {
		t.Fatal("unrecognised copy overwritten")
	}
	if _, err := os.Stat(filepath.Join(dir, ".shipped", "architect.md")); !os.IsNotExist(err) {
		t.Fatal("record written for an edited copy", err)
	}
	if got, err := editedRoles(dir); err != nil || strings.Join(got, ",") != "architect" {
		t.Fatalf("edited roles=%v, %v", got, err)
	}
}

func TestListNamesEditedRoleFiles(t *testing.T) {
	f := ticketFixture(t)
	dir := filepath.Join(filepath.Dir(f.Store.Path), "roles")
	if err := writeRoleFiles(dir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "worker.md"), []byte("my worker"))
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"human/terminal", "human"}, "list", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "dispatcher role=dispatcher") || !strings.Contains(out.String(), "\nroles/worker.md edited, behind the shipped text\n") || strings.Contains(out.String(), "roles/dispatcher.md edited") {
		t.Fatal(out.String())
	}
}

func TestSpawnWithRoleFile(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	mine := filepath.Join(t.TempDir(), "my-worker.md")
	writeFile(t, mine, []byte("my own role text"))
	f.Config.Agents[0].RoleFile = mine
	agentsPass(t, f)
	wantState(t, f, "1", "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text=?", "You are worker-1 in jax. Read "+mine+", then run jax whoami")
	if readFile(t, mine) != "my own role text" {
		t.Fatal("role_file rewritten")
	}
	entries, err := os.ReadDir(filepath.Join(filepath.Dir(f.Store.Path), "roles", ".shipped"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if strings.Join(names, ",") != "architect.md,concierge.md,dispatcher.md,reviewer.md,scheduler.md,worker.md" {
		t.Fatal("records", names)
	}
	if readFile(t, filepath.Join(filepath.Dir(f.Store.Path), "roles", "worker.md")) != string(shipped(t, "worker.md")) {
		t.Fatal("store copy not written")
	}
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"human/terminal", "human"}, "list", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "my-worker") || strings.Contains(out.String(), "edited") {
		t.Fatal(out.String())
	}
}

func TestMissingRoleFileFailsSpawn(t *testing.T) {
	f := liveRuntime(t, ticketFixture(t))
	f.Config.Agents[0].RoleFile = filepath.Join(t.TempDir(), "missing.md")
	agentsPass(t, f)
	if calls(t, "spawn") != 0 {
		t.Fatal("spawned without a role file")
	}
	wantState(t, f, "0", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='spawn'")
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='side_effect' AND detail LIKE 'role file worker-1%'")
	wantState(t, f, "0", "SELECT count(*) FROM item WHERE kind='dead'")
}

func TestRoleFileConfigResolution(t *testing.T) {
	home, user := t.TempDir(), t.TempDir()
	t.Setenv("JAX_HOME", home)
	t.Setenv("HOME", user)
	load := func(value string) (Config, error) {
		t.Helper()
		writeFile(t, filepath.Join(home, "config.toml"), []byte("[[agent]]\nname='architect'\nrole='architect'\nrole_file='"+value+"'\n"))
		return LoadConfig()
	}
	for value, want := range map[string]string{
		"~/roles/mine.md":   filepath.Join(user, "roles", "mine.md"),
		"mine/architect.md": filepath.Join(home, "mine", "architect.md"),
		"/abs/architect.md": "/abs/architect.md",
		"stores-notes/x.md": filepath.Join(home, "stores-notes", "x.md"),
	} {
		config, err := load(value)
		if err != nil || config.Agents[0].RoleFile != want {
			t.Errorf("%s => %+v, %v; want %s", value, config.Agents, err, want)
		}
	}
	stores := filepath.Join(home, "stores", "key", "roles")
	writeFile(t, filepath.Join(stores, "architect.md"), []byte("store copy"))
	link := filepath.Join(user, "link.md")
	if err := os.Symlink(filepath.Join(stores, "architect.md"), link); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"stores/key/roles/architect.md", filepath.Join(stores, "architect.md"), "~/link.md"} {
		if _, err := load(value); err == nil || err.Error() != "role_file must not name a store file; edit the store copy instead" {
			t.Errorf("%s accepted: %v", value, err)
		}
	}
}

func TestConfigBlockRoleFile(t *testing.T) {
	a := AgentConfig{Name: "worker-1", Role: "worker"}
	raw, _ := configBlock(a)
	if raw != `{"cli":[],"env":{},"family":"","model":"","name":"worker-1","role":"worker"}` {
		t.Fatal(raw)
	}
	a.RoleFile = "/roles/mine.md"
	raw, _ = configBlock(a)
	if !strings.Contains(raw, `"role_file":"/roles/mine.md"`) {
		t.Fatal(raw)
	}
	f := ticketFixture(t)
	if _, err := f.Store.DB.Exec(`INSERT INTO kv(key,value) VALUES('agent_config:worker-1',?)`, raw); err != nil {
		t.Fatal(err)
	}
	if applied, err := appliedConfig(f.Store.DB, AgentConfig{Name: "worker-1"}); err != nil || applied.RoleFile != "/roles/mine.md" {
		t.Fatalf("applied=%+v, %v", applied, err)
	}
}

func TestRoleFileUpgradeAndChange(t *testing.T) {
	f := ticketFixture(t)
	runBookkeep(t, f, f.EnsureAgents)
	v0 := `{"cli":[],"env":{},"family":"openai","model":"","name":"worker-1","role":"worker"}`
	_, hash := configBlock(f.Config.Agents[0])
	if _, err := f.Store.DB.Exec(`INSERT INTO kv(key,value) VALUES('agent_seen:worker-1',?),('agent_config:worker-1',?);UPDATE agent SET config_sha=? WHERE name='worker-1'`, v0, v0, hash); err != nil {
		t.Fatal(err)
	}
	if err := f.passConfigs(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "0", "SELECT count(*) FROM log WHERE kind='org_change'")
	wantState(t, f, "0", "SELECT change_pending FROM agent WHERE name='worker-1'")
	wantState(t, f, v0, "SELECT value FROM kv WHERE key='agent_seen:worker-1'")

	f.Config.Agents[0].RoleFile = "/roles/mine.md"
	if err := f.passConfigs(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantState(t, f, "1", "SELECT count(*) FROM log WHERE kind='org_change' AND json_extract(detail,'$.changes.role_file.new')='/roles/mine.md'")
	// The change applies at the next spawn, even while the agent holds a claim.
	addTickets(t, f)
	if _, err := f.Store.DB.Exec("UPDATE ticket SET owner='worker-1',status='in_progress' WHERE id='T-1'"); err != nil {
		t.Fatal(err)
	}
	ticketWrite(t, f, "pass", "pass agents", func(tx *store.Tx) (string, error) {
		return "applied", applySpawnConfig(tx, f.Config.Agents[0])
	}, 0)
	if applied, err := appliedConfig(f.Store.DB, f.Config.Agents[0]); err != nil || applied.RoleFile != "/roles/mine.md" {
		t.Fatalf("applied=%+v, %v", applied, err)
	}
}

func TestArchitectRoleChangeGating(t *testing.T) {
	type hold struct{ question, cut, restart bool }
	for _, tc := range []struct {
		name     string
		from, to string
		hold     hold
		pending  bool
	}{
		{"to architect, free", "worker", "architect", hold{}, false},
		{"to architect, own open question", "worker", "architect", hold{question: true}, true},
		{"from architect, open question", "architect", "worker", hold{question: true}, true},
		{"from architect, cut pending", "architect", "worker", hold{cut: true}, true},
		{"from architect, restart pending", "architect", "dispatcher", hold{restart: true}, true},
		{"worker to dispatcher, cut pending", "worker", "dispatcher", hold{cut: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := ticketFixture(t)
			f.Config.Agents = []AgentConfig{{Name: "agent-1", Role: tc.from}}
			runBookkeep(t, f, f.EnsureAgents)
			ticketWrite(t, f, "pass", "pass agents", func(tx *store.Tx) (string, error) {
				return "applied", applySpawnConfig(tx, f.Config.Agents[0])
			}, 0)
			if tc.hold.question {
				ticketWrite(t, f, "agent-1", "ask", func(tx *store.Tx) (string, error) { return addItem(tx, "question", "", "Which?", false) }, 0)
			}
			for key, set := range map[string]bool{"cut_pending:agent-1": tc.hold.cut, "restart_pending:agent-1": tc.hold.restart} {
				if set {
					if _, err := f.Store.DB.Exec("INSERT INTO kv(key,value) VALUES(?,'x')", key); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.Config.Agents[0].Role = tc.to
			if err := f.passConfigs(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := map[bool]string{true: "1", false: "0"}[tc.pending]
			wantState(t, f, want, "SELECT change_pending FROM agent WHERE name='agent-1'")
			ticketWrite(t, f, "pass", "pass agents", func(tx *store.Tx) (string, error) {
				return "applied", applySpawnConfig(tx, f.Config.Agents[0])
			}, 0)
			applied, err := appliedConfig(f.Store.DB, f.Config.Agents[0])
			if err != nil {
				t.Fatal(err)
			}
			if wantRole := map[bool]string{true: tc.from, false: tc.to}[tc.pending]; applied.Role != wantRole {
				t.Fatalf("applied role=%s want %s", applied.Role, wantRole)
			}
			wantState(t, f, want, "SELECT change_pending FROM agent WHERE name='agent-1'")
		})
	}
}

func TestArchitectWhoami(t *testing.T) {
	f := remoteFactory(t)
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "architect", Role: "architect"})
	architect := Actor{"architect", "architect"}
	ask := func(question string) string {
		return ticketWrite(t, f, "architect", "ask", func(tx *store.Tx) (string, error) { return f.Ask(tx, architect, question, AskArgs{}) }, 0).Result
	}
	long := "Which store should the rate limiter use?\n| R | requirement |\n" + strings.Repeat("x", 80)
	ask(long)
	ask("Handover: spec ready")
	ticketWrite(t, f, "human/terminal", "answer", func(tx *store.Tx) (string, error) {
		return f.Answer(tx, Actor{"human/terminal", "human"}, "N-1", "sqlite", "", "")
	}, 0)
	if _, err := f.Store.DB.Exec("INSERT INTO kv(key,value) VALUES('cut_pending:architect','v2'),('restart_pending:architect','cut')"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := f.Read(context.Background(), architect, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	origin := strings.TrimSpace(gitSpec(t, filepath.Dir(f.Store.RepoPath), "remote", "get-url", "origin"))
	head := strings.ReplaceAll(long, "\n", " ")[:80]
	want := "origin " + origin + "\nforge git\nN-1 state=answered body=" + head + " answer=sqlite\nN-2 state=open body=Handover: spec ready answer=-\ncut_pending=v2\nrestart_pending=cut\n"
	if !strings.HasPrefix(out.String(), "architect\n") || !strings.HasSuffix(out.String(), want) {
		t.Fatalf("whoami=%q\nwant suffix %q", out.String(), want)
	}
	out.Reset()
	if err := f.Read(context.Background(), Actor{"worker-1", "worker"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "origin "+origin+"\nforge git\n") {
		t.Fatalf("worker whoami=%q", out.String())
	}
}

func TestWhoamiOriginUnknown(t *testing.T) {
	f := ticketFixture(t)
	var out bytes.Buffer
	if err := f.Read(context.Background(), Actor{"worker-1", "worker"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "origin unknown\nforge git\n") {
		t.Fatalf("whoami=%q", out.String())
	}
	f.Config.Forge = "github"
	out.Reset()
	if err := f.Read(context.Background(), Actor{"worker-1", "worker"}, "whoami", "", false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "origin unknown\nforge github\n") {
		t.Fatalf("github whoami=%q", out.String())
	}
}

func TestArchitectIdentityFromHome(t *testing.T) {
	f := ticketFixture(t)
	f.Config.Agents = append(f.Config.Agents, AgentConfig{Name: "architect", Role: "architect"})
	home := filepath.Join(f.Store.Home, "homes", f.Store.Key, "architect", "repo", "docs")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	actor, err := ResolveActor(context.Background(), f.Store, home, "", f.Config)
	if err != nil || actor != (Actor{"architect", "architect"}) {
		t.Fatalf("actor=%+v, %v", actor, err)
	}
}

func TestArchitectQueueUsesAbsoluteHomePath(t *testing.T) {
	text := string(shipped(t, "architect.md"))
	absolute := "`$JAX_HOME/homes/$JAX_KEY/$JAX_AGENT/queue.md`"
	if strings.Contains(text, "`queue.md`") || strings.Count(text, absolute) < 5 || !strings.Contains(text, "parent is your absolute agent home") {
		t.Fatal("architect queue does not consistently use its absolute home path")
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "/queue.md") && len(line) > 80 {
			t.Fatal("queue instructions exceed line width", line)
		}
	}
}

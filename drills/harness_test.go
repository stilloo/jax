package drills

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const initialSpec = "[S-1] First requirement\n[S-2] Second requirement\n"

type harness struct {
	t                             *testing.T
	root, bin, repo, origin, home string
	fake, github, key             string
	forge                         string
	expectedViolations            string
	env                           map[string]string
	now                           time.Time
	db                            *sql.DB
	expectedSideEffects           string
	// extraAgents are configured beyond the dispatcher and two workers; the
	// scenario gives each of them a role step too.
	extraAgents []string
}

type runtimeEvent struct {
	Op, Name, Text, Cwd, Output string
	Argv                        []string
	Code                        int
}

type needsYou struct {
	Items []struct{ ID, Kind, Ticket, Body string }
	Ready []struct {
		Ticket, Ref, Head string
		PR                int
	} `json:"ready"`
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	started := time.Now()
	root := t.TempDir()
	h := &harness{t: t, forge: "github", root: root, bin: filepath.Join(root, "bin"), repo: filepath.Join(root, "clone"), origin: filepath.Join(root, "origin.git"), home: filepath.Join(root, "home"), fake: filepath.Join(root, "runtime"), github: filepath.Join(root, "github"), env: map[string]string{}, now: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)}
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, "JAX_") && !strings.HasPrefix(name, "GIT_") {
			h.env[name] = value
		}
	}
	for _, dir := range []string{h.bin, h.home, h.fake, h.github} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	for name, pkg := range map[string]string{"jax": "./cmd/jax", "jax-runtime-fake": "./cmd/jax-runtime-fake", "gh": "./drills/fakegh", "jax-forge-git": "./cmd/jax-forge-git", "jax-forge-github": "./cmd/jax-forge-github"} {
		h.exec(tree, false, 0, "go", "build", "-o", filepath.Join(h.bin, name), pkg)
	}
	for _, key := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		h.env[key] = t.TempDir()
	}
	h.env["PATH"] = h.bin + string(os.PathListSeparator) + h.env["PATH"]
	h.env["JAX_HOME"], h.env["JAX_FAKE_DIR"] = h.home, h.fake
	h.env["JAX_FAKE_GH"], h.env["JAX_FAKE_GH_REMOTE"] = h.github, h.origin
	h.env["GIT_CONFIG_NOSYSTEM"], h.env["GIT_CONFIG_GLOBAL"] = "1", os.DevNull
	h.write(filepath.Join(h.home, "config.toml"), `runtime='fake'
forge='github'
test_clock=true
[[agent]]
name='dispatcher'
role='dispatcher'
family='openai'
cli=['scripted-dispatcher']
[[agent]]
name='worker-1'
role='worker'
family='claude'
cli=['scripted-worker']
[[agent]]
name='worker-2'
role='worker'
family='openai'
cli=['scripted-worker']
`)
	h.write(filepath.Join(h.github, "prs.json"), "{}")
	h.git(root, "init", "--bare", "--initial-branch=main", "-q", h.origin)
	h.git(root, "clone", "-q", h.origin, h.repo)
	h.write(filepath.Join(h.repo, "spec.md"), initialSpec)
	h.git(h.repo, "add", "spec.md")
	h.commit(h.repo, "fixture")
	h.git(h.repo, "push", "-qu", "origin", "HEAD")
	h.env["GIT_SSH_COMMAND"] = "sh " + filepath.Join(tree, "drills/testdata/ssh")
	h.env["GIT_SSH_VARIANT"] = "ssh"
	h.git(h.repo, "remote", "set-url", "origin", "git@github.invalid:fixture/repo.git")
	h.run(h.repo, 0, "spec", "freeze", filepath.Join(h.repo, "spec.md"))
	paths, err := filepath.Glob(filepath.Join(h.home, "stores", "*", "jax.db"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("store paths=%v: %v", paths, err)
	}
	h.key = filepath.Base(filepath.Dir(paths[0]))
	h.env["JAX_FAKE_KEY"] = h.key
	uri := url.URL{Scheme: "file", Path: paths[0]}
	h.db, err = sql.Open("sqlite", uri.String()+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	h.db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		want := h.expectedViolations
		if want == "" {
			want = "0"
		}
		h.want(want, "SELECT count(*) FROM log WHERE kind='violation'")
		sideEffects := h.expectedSideEffects
		if sideEffects == "" {
			sideEffects = "0"
		}
		h.want(sideEffects, "SELECT count(*) FROM log WHERE kind='side_effect'")
		var state map[string]struct{ Failure string }
		data, err := os.ReadFile(filepath.Join(h.fake, "state.json"))
		if err == nil {
			if err := json.Unmarshal(data, &state); err != nil {
				t.Error(err)
			}
			for name, agent := range state {
				if agent.Failure != "" {
					t.Errorf("%s: %s", name, agent.Failure)
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
		h.db.Close()
		t.Logf("drill elapsed: %s", time.Since(started).Round(time.Millisecond))
	})
	return h
}

func (h *harness) environment(timer bool) []string {
	env := make([]string, 0, len(h.env)+2)
	for name, value := range h.env {
		env = append(env, name+"="+value)
	}
	env = append(env, "JAX_TEST_NOW="+h.now.Format(time.RFC3339))
	if timer {
		env = append(env, "JAX_AGENT=timer")
	}
	sort.Strings(env)
	return env
}

func (h *harness) exec(cwd string, timer bool, want int, program string, args ...string) string {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = cwd, h.environment(timer), time.Second
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			h.t.Fatalf("%s %v in %s: %v: %s", program, args, cwd, err, out)
		}
		code = exit.ExitCode()
	}
	if code != want {
		h.t.Fatalf("%s %v in %s: exit=%d want=%d: %s", program, args, cwd, code, want, out)
	}
	return strings.TrimSpace(string(out))
}
func (h *harness) run(cwd string, code int, args ...string) string {
	h.t.Helper()
	return h.exec(cwd, false, code, filepath.Join(h.bin, "jax"), args...)
}
func (h *harness) pass() {
	h.t.Helper()
	h.exec(h.repo, true, 0, filepath.Join(h.bin, "jax"), "pass")
}
func (h *harness) git(cwd string, args ...string) string {
	h.t.Helper()
	return h.exec(cwd, false, 0, "git", args...)
}
func (h *harness) commit(cwd, message string) string {
	h.t.Helper()
	h.git(cwd, "-c", "user.name=Drill", "-c", "user.email=drill@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath="+os.DevNull, "commit", "--allow-empty", "-qm", message)
	return h.git(cwd, "rev-parse", "HEAD")
}
func (h *harness) write(path, text string) string {
	h.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		h.t.Fatal(err)
	}
	return path
}
func (h *harness) agentHome(name string) string {
	h.t.Helper()
	path := filepath.Join(h.home, "homes", h.key, name)
	if err := os.MkdirAll(path, 0700); err != nil {
		h.t.Fatal(err)
	}
	return path
}
func (h *harness) worktree(ticket string, claim int) string {
	return filepath.Join(h.home, "worktrees", h.key, fmt.Sprintf("%s-c%d", ticket, claim))
}
func (h *harness) addTickets(extra ...string) {
	h.t.Helper()
	path := h.write(filepath.Join(h.root, "tickets.toml"), `[[ticket]]
id='T-1'
title='First'
body='First task'
owns=['S-1']
[[ticket]]
id='T-2'
title='Second'
body='Second task'
owns=['S-2']
`+strings.Join(extra, "\n"))
	h.run(h.agentHome("dispatcher"), 0, "ticket", "add", path)
}
func (h *harness) scenario(text string) {
	h.t.Helper()
	var roles strings.Builder
	for _, name := range append([]string{"dispatcher", "worker-1", "worker-2"}, h.extraAgents...) {
		fmt.Fprintf(&roles, "[[agent.%s.step]]\non='You are %s in jax.'\n", name, name)
	}
	h.write(filepath.Join(h.fake, "scenario.toml"), roles.String()+text)
}
func (h *harness) value(query string, args ...any) string {
	h.t.Helper()
	var value string
	if err := h.db.QueryRow(query, args...).Scan(&value); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	return value
}
func (h *harness) want(want, query string, args ...any) {
	h.t.Helper()
	if got := h.value(query, args...); got != want {
		h.t.Errorf("%s = %q, want %q", query, got, want)
	}
}
func (h *harness) events() []runtimeEvent {
	h.t.Helper()
	file, err := os.Open(filepath.Join(h.fake, "log.jsonl"))
	if err != nil {
		h.t.Fatal(err)
	}
	defer file.Close()
	var events []runtimeEvent
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var event runtimeEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			h.t.Fatal(err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		h.t.Fatal(err)
	}
	return events
}
func (h *harness) ran(worker, cwd string, args ...string) {
	h.t.Helper()
	for _, e := range h.events() {
		if e.Op == "run" && e.Name == "jax-"+h.key+"-"+worker+"-g0" && e.Cwd == cwd && slices.Equal(e.Argv, args) && e.Code == 0 {
			return
		}
	}
	h.t.Fatalf("no successful scenario run by %s in %s: %v", worker, cwd, args)
}
func (h *harness) digest() needsYou {
	h.t.Helper()
	out := h.run(h.repo, 0, "needs-you", "--json")
	var n needsYou
	if err := json.Unmarshal([]byte(out), &n); err != nil {
		h.t.Fatalf("needs-you JSON: %v: %s", err, out)
	}
	return n
}

const startWorkers = `[[agent.worker-1.step]]
on='T-1 assigned'
cd='{worktree T-1 1}'
run=[['jax','req','start','T-1','--claim','1']]
[[agent.worker-2.step]]
on='T-2 assigned'
cd='{worktree T-2 1}'
run=[['jax','req','start','T-2','--claim','1']]
`

func staffedHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.scenario("")
	h.pass()
	h.want("3", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
	h.addTickets()
	return h
}
func (h *harness) assign(ticket, owner string) {
	h.t.Helper()
	h.run(h.agentHome("dispatcher"), 0, "assign", ticket, owner)
}
func (h *harness) pr(number int, ticket string, claim int) string {
	h.t.Helper()
	cwd := h.worktree(ticket, claim)
	branch := fmt.Sprintf("jax/%s-c%d", ticket, claim)
	h.git(cwd, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	state := h.prState()
	data, err := json.Marshal(map[string]any{"branch": branch, "state": "OPEN", "body": "Drill pull request", "checks": "SUCCESS", "mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN"})
	if err != nil {
		h.t.Fatal(err)
	}
	state[fmt.Sprint(number)] = data
	h.savePRs(state)
	return h.git(cwd, "rev-parse", "HEAD")
}
func (h *harness) prState() map[string]json.RawMessage {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.github, "prs.json"))
	if err != nil {
		h.t.Fatal(err)
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(data, &state); err != nil {
		h.t.Fatal(err)
	}
	return state
}
func (h *harness) savePRs(state map[string]json.RawMessage) {
	h.t.Helper()
	data, err := json.Marshal(state)
	if err != nil {
		h.t.Fatal(err)
	}
	h.write(filepath.Join(h.github, "prs.json"), string(data))
}
func (h *harness) merge(number int) {
	h.t.Helper()
	if h.forge == "git" {
		clone := filepath.Join(h.root, "merge-clone")
		h.git(h.root, "clone", "-q", h.origin, clone)
		h.git(clone, "merge", "--ff-only", "origin/jax/T-1-c1")
		h.git(clone, "push", "-q", "origin", "HEAD:refs/heads/main")
		return
	}
	state := h.prState()
	var pr map[string]any
	if err := json.Unmarshal(state[fmt.Sprint(number)], &pr); err != nil {
		h.t.Fatal(err)
	}
	pr["state"] = "MERGED"
	data, err := json.Marshal(pr)
	if err != nil {
		h.t.Fatal(err)
	}
	state[fmt.Sprint(number)] = data
	h.savePRs(state)
}
func (h *harness) done(ticket string, claim, pr int) string {
	h.t.Helper()
	head := h.pr(pr, ticket, claim)
	ref := fmt.Sprint(pr)
	if h.forge == "git" {
		ref = fmt.Sprintf("jax/%s-c%d", ticket, claim)
	}
	h.run(h.worktree(ticket, claim), 0, "req", "done", ticket, "--claim", fmt.Sprint(claim), "--sha", head, "--ref", ref)
	return head
}
func (h *harness) review(round, version int, head, findings string, code int) string {
	h.t.Helper()
	path := h.write(filepath.Join(h.root, "review.toml"), "families=['openai']\n"+findings)
	return h.run(h.agentHome("dispatcher"), code, "review", "T-1", "--claim", "1", "--spec-version", fmt.Sprint(version), "--head", head, "--round", fmt.Sprint(round), "--file", path)
}
func finding(id, state string) string {
	return fmt.Sprintf("[[finding]]\nid=%q\nseverity='medium'\nstate=%q\nevidence='Verified fix'\n", id, state)
}
func (h *harness) ready(pr int, head string) {
	h.t.Helper()
	out := h.run(h.repo, 0, "ready", "T-1")
	if strings.Count(out, "PASS ") != 6 || strings.Contains(out, "FAIL ") {
		h.t.Fatalf("ready: %s", out)
	}
	n := h.digest()
	ref := fmt.Sprint(pr)
	if h.forge == "git" {
		ref = "jax/T-1-c1"
	}
	if len(n.Ready) != 1 || n.Ready[0].Ticket != "T-1" || n.Ready[0].Ref != ref || n.Ready[0].Head != head {
		h.t.Fatalf("ready_prs=%+v", n.Ready)
	}
}

func (h *harness) snapshot(query string, args ...any) string {
	h.t.Helper()
	rows, err := h.db.Query(query, args...)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		h.t.Fatal(err)
	}
	var records [][]any
	for rows.Next() {
		values, refs := make([]any, len(columns)), make([]any, len(columns))
		for i := range refs {
			refs[i] = &values[i]
		}
		if err := rows.Scan(refs...); err != nil {
			h.t.Fatal(err)
		}
		records = append(records, values)
	}
	if err := rows.Err(); err != nil {
		h.t.Fatal(err)
	}
	data, err := json.Marshal(records)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

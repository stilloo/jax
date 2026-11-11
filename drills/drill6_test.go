package drills

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type architectAgent struct{ name, roleFile string }

// frontDoorHarness extends the drill config with architects. The one-hour
// pass interval keeps the drill's clock advances, up to two hours between
// passes, from reading as laptop sleep, which suspends the restart rules.
func frontDoorHarness(t *testing.T, architects ...architectAgent) *harness {
	t.Helper()
	h := newHarness(t)
	var blocks strings.Builder
	for _, a := range architects {
		fmt.Fprintf(&blocks, "[[agent]]\nname='%s'\nrole='architect'\nfamily='claude'\ncli=['scripted-architect']\n", a.name)
		if a.roleFile != "" {
			fmt.Fprintf(&blocks, "role_file='%s'\n", a.roleFile)
		}
		h.extraAgents = append(h.extraAgents, a.name)
	}
	h.editConfig(func(config string) string { return "pass_every='1h'\n" + config + blocks.String() })
	h.scenario("")
	return h
}

func (h *harness) editConfig(edit func(string) string) {
	h.t.Helper()
	path := filepath.Join(h.home, "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		h.t.Fatal(err)
	}
	h.write(path, edit(string(data)))
}

// bind points the harness's failures at a sub-test and restores the parent.
func (h *harness) bind(t *testing.T) func() {
	old := h.t
	h.t = t
	return func() { h.t = old }
}

// hook records a session hook under the agent's identity, as its CLI would.
func (h *harness) hook(agent, kind string) {
	h.t.Helper()
	cmd := exec.Command(filepath.Join(h.bin, "jax"), "__hook", kind)
	cmd.Dir = h.agentHome(agent)
	cmd.Env = append(h.environment(false), "JAX_AGENT="+agent)
	cmd.Stdin = strings.NewReader("{}")
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		h.t.Fatalf("%s %s hook: %s %v", agent, kind, out, err)
	}
}

// ack has each agent consume its delivered doorbells, so the idle-doorbell
// restart stays out of clauses about something else.
func (h *harness) ack(agents ...string) {
	h.t.Helper()
	for _, agent := range agents {
		h.hook(agent, "prompt")
	}
}

// setState sets the fake runtime's state for the agent's current session.
func (h *harness) setState(agent, state string) {
	h.t.Helper()
	handle := h.value("SELECT handle FROM agent WHERE name=?", agent)
	path := filepath.Join(h.fake, "state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		h.t.Fatal(err)
	}
	var sessions map[string]map[string]any
	if err := json.Unmarshal(data, &sessions); err != nil {
		h.t.Fatal(err)
	}
	if sessions[handle] == nil {
		h.t.Fatalf("no fake session %s", handle)
	}
	sessions[handle]["state"] = state
	if data, err = json.Marshal(sessions); err != nil {
		h.t.Fatal(err)
	}
	h.write(path, string(data))
}

// bells lists the doorbells the fake runtime received for every session of
// the agent, oldest first.
func (h *harness) bells(agent string) []runtimeEvent {
	h.t.Helper()
	prefix := "jax-" + h.key + "-" + agent + "-g"
	var bells []runtimeEvent
	for _, e := range h.events() {
		gen, ok := strings.CutPrefix(e.Name, prefix)
		if e.Op == "doorbell" && ok && gen != "" && strings.Trim(gen, "0123456789") == "" {
			bells = append(bells, e)
		}
	}
	return bells
}

func (h *harness) rang(agent, text string) bool {
	h.t.Helper()
	for _, e := range h.bells(agent) {
		if e.Text == text {
			return true
		}
	}
	return false
}

// holdOutbox takes the delivery lock of one outbox row, as a concurrent
// delivery would, so that row stays undelivered until the release.
func (h *harness) holdOutbox(id int64) func() {
	h.t.Helper()
	dir := filepath.Join(h.home, "stores", h.key, "outbox-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		h.t.Fatal(err)
	}
	file, err := os.OpenFile(filepath.Join(dir, strconv.FormatInt(id, 10)), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		h.t.Fatal(err)
	}
	return func() { syscall.Flock(int(file.Fd()), syscall.LOCK_UN); file.Close() }
}

func (h *harness) roleDoorbell(agent, path string) string {
	return fmt.Sprintf("You are %s in jax. Read %s, then run jax whoami", agent, path)
}
func (h *harness) storeRole(role string) string {
	return filepath.Join(h.home, "stores", h.key, "roles", role+".md")
}
func shippedRole(t *testing.T, role string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "roles", role+".md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
func (h *harness) read(path string) string {
	h.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

// designFile writes a file on the architect's design branch in its home.
func (h *harness) designFile(architect, name, text string) string {
	h.t.Helper()
	dir := filepath.Join(h.agentHome(architect), "repo", "docs", "design", "rate-limits")
	if err := os.MkdirAll(dir, 0700); err != nil {
		h.t.Fatal(err)
	}
	return h.write(filepath.Join(dir, name), text)
}
func (h *harness) ask(architect string, args ...string) string {
	h.t.Helper()
	id := h.run(h.agentHome(architect), 0, append([]string{"ask"}, args...)...)
	if !strings.HasPrefix(id, "N-") {
		h.t.Fatalf("ask printed %q, want an item id", id)
	}
	return id
}

const rateLimitTickets = `[[ticket]]
id='T-1'
title='First'
body='First task'
owns=['S-1']
[[ticket]]
id='T-2'
title='Second'
body='Second task'
owns=['S-2']
[[ticket]]
id='T-3'
title='Verify'
body='Verify the spec'
owns=['S-3']
deps=['T-1','T-2']
`

func TestDrill6FrontDoor(t *testing.T) {
	h := frontDoorHarness(t, architectAgent{name: "architect"})
	fresh := frontDoorHarness(t, architectAgent{name: "architect"})
	custom := frontDoorHarness(t, architectAgent{name: "architect", roleFile: "my-roles/architect.md"})
	missing := frontDoorHarness(t, architectAgent{name: "architect", roleFile: "my-roles/missing.md"})
	pair := frontDoorHarness(t, architectAgent{name: "architect"}, architectAgent{name: "architect-2"})
	clause := func(name string, h *harness, body func(t *testing.T)) {
		t.Helper()
		if !t.Run(name, func(t *testing.T) { defer h.bind(t)(); body(t) }) {
			t.FailNow()
		}
	}
	others := []string{"dispatcher", "worker-1", "worker-2"}
	home := h.agentHome("architect")
	role := h.roleDoorbell("architect", h.storeRole("architect"))
	var cutBrief, restartBrief string
	var q1, q4 string

	clause("send before and after the spawn follows the role doorbell", h, func(t *testing.T) {
		h.run(h.repo, 0, "send", "architect", "add rate limits to the API; see LIN-412")
		h.pass()
		bells := h.bells("architect")
		if len(bells) != 2 || bells[0].Text != role || !strings.HasPrefix(bells[1].Text, "M-1 from human/terminal;") {
			t.Fatalf("first session doorbells: %+v", bells)
		}
		// The replacement's role row is the next outbox id; holding its lock
		// keeps it undelivered past the pass, as a concurrent delivery would.
		h.setState("architect", "exited")
		next, err := strconv.ParseInt(h.value("SELECT COALESCE(MAX(id),0)+1 FROM outbox"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		release := h.holdOutbox(next)
		h.pass()
		release()
		h.want("architect|1", "SELECT agent||'|'||(delivered_at IS NULL) FROM outbox WHERE id=? AND instr(text,'You are architect in jax.')=1", next)
		if bells := h.bells("architect"); len(bells) != 2 {
			t.Fatalf("held role doorbell delivered: %+v", bells)
		}
		h.run(h.repo, 0, "send", "architect", "context: limits are per key")
		bells = h.bells("architect")[2:]
		session := "jax-" + h.key + "-architect-g1"
		if len(bells) != 2 || bells[0].Name != session || bells[0].Text != role || bells[1].Name != session || !strings.HasPrefix(bells[1].Text, "M-2 from human/terminal;") {
			t.Fatalf("send after the spawn: %+v", bells)
		}
	})

	clause("unedited store role file refreshed, edited one kept and listed", h, func(t *testing.T) {
		old := "Worker role text from an earlier release.\n"
		h.write(h.storeRole("worker"), old)
		h.write(filepath.Join(h.home, "stores", h.key, "roles", ".shipped", "worker.md"), old)
		edited := shippedRole(t, "dispatcher") + "\nJudges: codex and claude.\n"
		h.write(h.storeRole("dispatcher"), edited)
		// Every spawn brings the store's role files up to the shipped text.
		h.setState("architect", "exited")
		h.pass()
		if got := h.read(h.storeRole("worker")); got != shippedRole(t, "worker") {
			t.Fatalf("unedited worker.md not refreshed: %q", got)
		}
		if got := h.read(filepath.Join(h.home, "stores", h.key, "roles", ".shipped", "worker.md")); got != shippedRole(t, "worker") {
			t.Fatalf("worker record not refreshed: %q", got)
		}
		if got := h.read(h.storeRole("dispatcher")); got != edited {
			t.Fatalf("edited dispatcher.md overwritten: %q", got)
		}
		out := h.run(h.repo, 0, "list")
		if !strings.Contains(out, "roles/dispatcher.md edited, behind the shipped text") || strings.Contains(out, "roles/worker.md edited") {
			t.Fatalf("list: %s", out)
		}
	})

	clause("pre_tool older than 2 h restarts an architect, an old stop hook does not", h, func(t *testing.T) {
		// Consuming the doorbells keeps the idle-doorbell restart out of it.
		h.ack("architect")
		h.hook("architect", "stop")
		h.now = h.now.Add(2*time.Hour + time.Minute)
		h.ack(others...)
		h.pass()
		h.want("0", "SELECT count(*) FROM log WHERE kind='restart' AND actor='architect' AND at>?", h.now.Add(-time.Hour).Format(time.RFC3339))
		h.hook("architect", "pre_tool")
		h.now = h.now.Add(time.Hour)
		h.ack(others...)
		h.pass()
		h.want("0", "SELECT count(*) FROM log WHERE kind='restart' AND actor='architect' AND at>?", h.now.Add(-time.Hour).Format(time.RFC3339))
		h.now = h.now.Add(time.Hour + time.Minute)
		h.ack(others...)
		h.pass()
		h.want("1", h.restartsQuery(), "architect", "hung")
		h.want("3", "SELECT spawn_gen FROM agent WHERE name='architect'")
	})

	clause("ask creates a ticketless item needs-you lists with the asker", h, func(t *testing.T) {
		q1 = h.ask("architect", "Which rate limit?", "--option", "100/min", "--option", "1000/min")
		h.want("question||architect|1|open", "SELECT kind||'|'||COALESCE(ticket,'')||'|'||created_by||'|'||spec_version||'|'||state FROM item WHERE id=?", q1)
		if out := h.run(h.repo, 0, "needs-you"); !strings.Contains(out, q1+" question (architect)\nWhich rate limit?\n1. 100/min\n2. 1000/min") {
			t.Fatalf("needs-you: %s", out)
		}
		var digest struct {
			Items []struct {
				ID, Ticket string
				CreatedBy  string `json:"created_by"`
			}
		}
		if err := json.Unmarshal([]byte(h.run(h.repo, 0, "needs-you", "--json")), &digest); err != nil {
			t.Fatal(err)
		}
		if len(digest.Items) != 1 || digest.Items[0].ID != q1 || digest.Items[0].Ticket != "" || digest.Items[0].CreatedBy != "architect" {
			t.Fatalf("needs-you --json: %+v", digest.Items)
		}
	})

	clause("dispatcher rule answer and human answer each ring the asker", h, func(t *testing.T) {
		h.run(h.repo, 0, "answer", q1, "1000/min", "--why", "Matches the paid tier")
		if !h.rang("architect", q1+" answered: 1000/min") {
			t.Fatalf("human answer did not ring the architect: %+v", h.bells("architect"))
		}
		h.want("1", "SELECT count(*) FROM taste WHERE item=? AND pick='1000/min'", q1)
		h.run(h.repo, 0, "taste", "promote", h.value("SELECT id FROM taste WHERE item=?", q1), "T1")
		q2 := h.ask("architect", "Which rate limit for the admin API?")
		h.run(h.agentHome("dispatcher"), 0, "answer", q2, "1000/min", "--rule", "T1")
		h.want("answered|dispatcher|rule:T1", "SELECT state||'|'||answered_by||'|'||answer_source FROM item WHERE id=?", q2)
		if !h.rang("architect", q2+" answered: 1000/min") {
			t.Fatalf("rule answer did not ring the architect: %+v", h.bells("architect"))
		}
	})

	clause("a dead item answered rings nobody", h, func(t *testing.T) {
		// The session the hung rule started works without a hook until silent.
		h.setState("architect", "working")
		h.now = h.now.Add(16 * time.Minute)
		h.ack(others...)
		h.pass()
		dead := h.value("SELECT id FROM item WHERE kind='dead' AND state='open' AND body='architect silent since spawn' AND created_by='pass'")
		outbox, bells := h.value("SELECT count(*) FROM outbox"), len(h.events())
		h.run(h.repo, 0, "answer", dead, "Replace the session")
		h.want("closed", "SELECT state FROM item WHERE id=?", dead)
		h.want(outbox, "SELECT count(*) FROM outbox")
		if got := len(h.events()); got != bells {
			t.Fatalf("answering a dead item reached the runtime: %+v", h.events()[bells:])
		}
		// Replace the silent session: the second automatic restart within the
		// hour, which the cut clause needs.
		h.setState("architect", "exited")
		h.pass()
		h.want("hung,exit", "SELECT group_concat(json_extract(detail,'$.reason')) FROM log WHERE kind='restart' AND actor='architect' AND at>?", h.now.Add(-time.Hour).Format(time.RFC3339))
	})

	clause("freeze under the architect's home closes its questions, sets cut_pending, rings it", h, func(t *testing.T) {
		q3 := h.ask("architect", "Per key or per IP?")
		spec := h.designFile("architect", "spec.md", initialSpec+"[S-3] Rate limit the API per key\n")
		q4 = h.ask("architect", "Handover: "+spec)
		if out := h.run(h.repo, 0, "spec", "freeze", spec); out != "applied" {
			t.Fatalf("freeze: %s", out)
		}
		h.want("2", "SELECT MAX(version) FROM spec")
		for _, id := range []string{q3, q4} {
			h.want("answered|frozen as v2|human/terminal", "SELECT state||'|'||answer||'|'||answered_by FROM item WHERE id=?", id)
			h.want("0", "SELECT count(*) FROM taste WHERE item=?", id)
		}
		h.want("v2", "SELECT value FROM kv WHERE key='cut_pending:architect'")
		if !h.rang("architect", "spec v2 frozen; cut tickets") {
			t.Fatalf("freeze did not ring the architect: %+v", h.bells("architect"))
		}
		cutBrief = h.run(home, 0, "whoami")
	})

	clause("freeze from another path closes nothing, sets nothing, rings nobody", fresh, func(t *testing.T) {
		fresh.pass()
		q := fresh.ask("architect", "Which rate limit?")
		spec := fresh.write(filepath.Join(fresh.repo, "spec.md"), initialSpec+"[S-3] Hand-written requirement\n")
		if out := fresh.run(fresh.repo, 0, "spec", "freeze", spec); out != "applied" {
			t.Fatalf("freeze: %s", out)
		}
		fresh.want("2", "SELECT MAX(version) FROM spec")
		fresh.want("open", "SELECT state FROM item WHERE id=?", q)
		fresh.want("0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%' OR key LIKE 'restart_pending:%'")
		fresh.want("0", "SELECT count(*) FROM outbox WHERE text LIKE 'spec % frozen%'")
	})

	clause("a second freeze is refused while cut_pending exists", h, func(t *testing.T) {
		next := h.write(filepath.Join(h.root, "next-spec.md"), initialSpec+"[S-3] Another design\n")
		if out := h.run(h.repo, 3, "spec", "freeze", next); out != "rejected:tickets of v2 not yet cut by architect" {
			t.Fatalf("second freeze: %s", out)
		}
		h.want("2", "SELECT MAX(version) FROM spec")
	})

	clause("architect ticket add lands tickets the pass assigns, clears cut_pending, sets restart_pending", h, func(t *testing.T) {
		// A working session defers the cut restart to its own clause.
		h.setState("architect", "working")
		tickets := h.designFile("architect", "tickets.toml", rateLimitTickets)
		if out := h.run(home, 0, "ticket", "add", tickets); out != "applied" {
			t.Fatalf("ticket add: %s", out)
		}
		h.want("1", "SELECT count(*) FROM log WHERE kind='request' AND command='ticket add' AND actor='architect' AND result='applied'")
		h.want("3", "SELECT count(*) FROM ticket WHERE status='open' AND epoch=2")
		h.want("0", "SELECT count(*) FROM kv WHERE key LIKE 'cut_pending:%'")
		h.want("cut", "SELECT value FROM kv WHERE key='restart_pending:architect'")
		restartBrief = h.run(home, 0, "whoami")
		h.pass()
		h.want("assigned/worker-1,assigned/worker-2,open/", "SELECT group_concat(status||'/'||COALESCE(owner,''),',') FROM (SELECT * FROM ticket ORDER BY id)")
	})

	clause("a rejected ticket add sets nothing", fresh, func(t *testing.T) {
		spec := fresh.designFile("architect", "spec.md", initialSpec+"[S-3] Hand-written requirement\n[S-4] Rate limit the API\n")
		fresh.run(fresh.repo, 0, "spec", "freeze", spec)
		fresh.want("v3", "SELECT value FROM kv WHERE key='cut_pending:architect'")
		tickets := fresh.designFile("architect", "tickets.toml", "[[ticket]]\nid='T-1'\ntitle='First'\nbody='First task'\nowns=['S-1']\n")
		kv := fresh.snapshot("SELECT * FROM kv ORDER BY key")
		if out := fresh.run(fresh.agentHome("architect"), 3, "ticket", "add", tickets); out != "rejected:uncovered spec items: S-2,S-3,S-4" {
			t.Fatalf("ticket add: %s", out)
		}
		fresh.want("0", "SELECT count(*) FROM ticket")
		if got := fresh.snapshot("SELECT * FROM kv ORDER BY key"); got != kv {
			t.Fatalf("rejected add changed kv: before=%s after=%s", kv, got)
		}
		fresh.want("0", "SELECT count(*) FROM kv WHERE key LIKE 'restart_pending:%'")
	})

	var idea string
	clause("deliveries are held while restart_pending exists", h, func(t *testing.T) {
		bells := len(h.bells("architect"))
		idea = h.run(h.repo, 0, "send", "architect", "idea: add request quotas")
		h.pass()
		h.want("1", "SELECT count(*) FROM outbox WHERE agent='architect' AND text LIKE ? AND delivered_at IS NULL", idea+" from human/terminal;%")
		if got := h.bells("architect"); len(got) != bells {
			t.Fatalf("held delivery reached the runtime: %+v", got[bells:])
		}
	})

	clause("the cut restart fires only when idle and leaves the cap untouched", h, func(t *testing.T) {
		window := "SELECT count(*) FROM log WHERE kind='restart' AND actor='architect' AND at>? AND json_extract(detail,'$.reason')<>'cut'"
		// The hung and exit restarts already fill the automatic cap.
		h.want("2", window, h.now.Add(-time.Hour).Format(time.RFC3339))
		h.want("0", h.restartsQuery(), "architect", "cut")
		h.setState("architect", "idle")
		h.pass()
		h.want("1", h.restartsQuery(), "architect", "cut")
		h.want("0", "SELECT count(*) FROM kv WHERE key='restart_pending:architect'")
		h.want("0", "SELECT count(*) FROM item WHERE kind='dead' AND state='open'")
		session := "jax-" + h.key + "-architect-g" + h.value("SELECT spawn_gen FROM agent WHERE name='architect'")
		var fresh []string
		for _, e := range h.bells("architect") {
			if e.Name == session {
				fresh = append(fresh, e.Text)
			}
		}
		if len(fresh) != 2 || fresh[0] != role || !strings.HasPrefix(fresh[1], idea+" from human/terminal;") {
			t.Fatalf("fresh session doorbells: %q", fresh)
		}
		// Past the hung restart's hour the cut is still inside the window; one
		// more automatic restart fits only because the cut is not counted.
		h.now = h.now.Add(50 * time.Minute)
		h.want("1", window, h.now.Add(-time.Hour).Format(time.RFC3339))
		h.ack(append(others, "architect")...)
		h.setState("architect", "exited")
		h.pass()
		h.want("exit,cut,exit", "SELECT group_concat(json_extract(detail,'$.reason')) FROM log WHERE kind='restart' AND actor='architect' AND at>?", h.now.Add(-time.Hour).Format(time.RFC3339))
		h.want("0", "SELECT count(*) FROM log WHERE kind='dead' AND actor='architect' AND json_extract(detail,'$.reason')='restart_limit'")
	})

	clause("whoami prints the architect's items, flags and the origin URL", h, func(t *testing.T) {
		origin := "origin git@github.invalid:fixture/repo.git\n"
		out := h.run(home, 0, "whoami") + "\n"
		for _, want := range []string{origin, q1 + " state=answered body=Which rate limit? 1. 100/min 2. 1000/min answer=1000/min\n", q4 + " state=answered body=Handover: "} {
			if !strings.Contains(out, want) {
				t.Fatalf("whoami lacks %q: %s", want, out)
			}
		}
		if strings.Contains(out, "_pending=") {
			t.Fatalf("whoami shows cleared flags: %s", out)
		}
		if !strings.Contains(cutBrief, "\ncut_pending=v2") || !strings.Contains(restartBrief, "\nrestart_pending=cut") {
			t.Fatalf("whoami flags: after freeze %q, after cut %q", cutBrief, restartBrief)
		}
		if out := h.run(h.agentHome("dispatcher"), 0, "whoami") + "\n"; !strings.Contains(out, origin) || strings.Contains(out, " state=") {
			t.Fatalf("dispatcher whoami: %s", out)
		}
	})

	clause("unconsumed restart: idle after 15 minutes, not busy, not consumed", h, func(t *testing.T) {
		h.ack(append(others, "architect")...)
		for _, agent := range others {
			h.run(h.repo, 0, "send", agent, "status check")
		}
		h.setState("worker-2", "working")
		h.hook("dispatcher", "prompt")
		delivery := h.value("SELECT MAX(id) FROM log WHERE kind='delivered' AND actor='worker-1'")
		h.now = h.now.Add(14 * time.Minute)
		h.ack("architect")
		h.pass()
		h.want("0", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='unconsumed'")
		h.now = h.now.Add(2 * time.Minute)
		h.ack("architect")
		h.pass()
		h.want("1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='unconsumed'")
		h.want(delivery, "SELECT json_extract(detail,'$.delivery') FROM log WHERE kind='restart' AND actor='worker-1' AND json_extract(detail,'$.reason')='unconsumed'")
		h.ack(append(others, "architect")...)
		h.pass()
		h.want("1", "SELECT count(*) FROM log WHERE kind='restart' AND json_extract(detail,'$.reason')='unconsumed'")
	})

	clause("role_file: doorbell names it, never refreshed or listed; a store path is refused; a change applies at the next spawn", custom, func(t *testing.T) {
		mine := filepath.Join(custom.home, "my-roles", "architect.md")
		if err := os.MkdirAll(filepath.Dir(mine), 0700); err != nil {
			t.Fatal(err)
		}
		text := "My own architect process.\n"
		custom.write(mine, text)
		custom.pass()
		bells := custom.bells("architect")
		if len(bells) != 1 || bells[0].Text != custom.roleDoorbell("architect", mine) {
			t.Fatalf("role doorbell: %+v", bells)
		}
		if got := custom.read(mine); got != text {
			t.Fatalf("role_file rewritten: %q", got)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(mine), ".shipped")); !os.IsNotExist(err) {
			t.Fatalf("role_file got a shipped record: %v", err)
		}
		if got := custom.read(custom.storeRole("architect")); got != shippedRole(t, "architect") {
			t.Fatal("store copy of the architect role not written")
		}
		custom.write(mine, text+"Edited later.\n")
		if out := custom.run(custom.repo, 0, "list"); strings.Contains(out, "edited") {
			t.Fatalf("list names a role_file: %s", out)
		}

		link := filepath.Join(custom.root, "linked-roles")
		if err := os.Symlink(filepath.Dir(custom.storeRole("architect")), link); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{custom.storeRole("architect"), filepath.Join(link, "architect.md")} {
			custom.editConfig(func(config string) string {
				return strings.Replace(config, "role_file='my-roles/architect.md'", "role_file='"+path+"'", 1)
			})
			if out := custom.run(custom.repo, 1, "list"); !strings.Contains(out, "role_file must not name a store file; edit the store copy instead") {
				t.Fatalf("store role_file %s accepted: %s", path, out)
			}
			custom.editConfig(func(config string) string {
				return strings.Replace(config, "role_file='"+path+"'", "role_file='my-roles/architect.md'", 1)
			})
		}

		next := custom.write(filepath.Join(filepath.Dir(mine), "architect-v2.md"), "My revised architect process.\n")
		custom.editConfig(func(config string) string {
			return strings.Replace(config, "role_file='my-roles/architect.md'", "role_file='my-roles/architect-v2.md'", 1)
		})
		custom.pass()
		custom.want(mine+"|"+next, "SELECT json_extract(detail,'$.changes.role_file.old')||'|'||json_extract(detail,'$.changes.role_file.new') FROM log WHERE kind='org_change' AND actor='architect'")
		if bells := custom.bells("architect"); len(bells) != 1 {
			t.Fatalf("change reached the running session: %+v", bells)
		}
		custom.setState("architect", "exited")
		custom.pass()
		bells = custom.bells("architect")
		if len(bells) != 2 || bells[1].Name != "jax-"+custom.key+"-architect-g1" || bells[1].Text != custom.roleDoorbell("architect", next) {
			t.Fatalf("next spawn doorbell: %+v", bells)
		}
	})

	clause("a missing role_file fails the spawn without adoption", missing, func(t *testing.T) {
		missing.expectedSideEffects = "1"
		missing.pass()
		missing.want("1", "SELECT count(*) FROM log WHERE kind='side_effect' AND result LIKE 'failed:%' AND detail='role file architect'")
		missing.want("0", "SELECT count(*) FROM agent WHERE name='architect' AND handle IS NOT NULL")
		missing.want("3", "SELECT count(*) FROM agent WHERE handle IS NOT NULL")
		missing.want("0", "SELECT count(*) FROM outbox WHERE agent='architect'")
		for _, e := range missing.events() {
			if strings.HasPrefix(e.Name, "jax-"+missing.key+"-architect-") {
				t.Fatalf("runtime saw the architect: %+v", e)
			}
		}
	})

	clause("two architects, one idea each, independent", pair, func(t *testing.T) {
		pair.pass()
		pair.run(pair.repo, 0, "send", "architect", "add rate limits")
		pair.run(pair.repo, 0, "send", "architect-2", "add an audit log")
		qa := pair.ask("architect", "Which rate limit?")
		qb := pair.ask("architect-2", "Which events to audit?")
		pair.want("architect", "SELECT created_by FROM item WHERE id=?", qa)
		pair.want("architect-2", "SELECT created_by FROM item WHERE id=?", qb)
		if out := pair.run(pair.agentHome("architect"), 0, "inbox"); !strings.Contains(out, "add rate limits") || strings.Contains(out, "audit") {
			t.Fatalf("architect inbox: %s", out)
		}
		if out := pair.run(pair.agentHome("architect-2"), 0, "inbox"); !strings.Contains(out, "add an audit log") || strings.Contains(out, "rate limits") {
			t.Fatalf("architect-2 inbox: %s", out)
		}

		specA := pair.designFile("architect", "spec.md", initialSpec+"[S-3] Rate limit the API\n")
		specB := pair.designFile("architect-2", "spec.md", initialSpec+"[S-3] Audit every write\n")
		pair.run(pair.repo, 0, "spec", "freeze", specA)
		pair.want("answered", "SELECT state FROM item WHERE id=?", qa)
		pair.want("open", "SELECT state FROM item WHERE id=?", qb)
		pair.want("cut_pending:architect=v2", "SELECT group_concat(key||'='||value) FROM kv WHERE key LIKE '%_pending:%'")
		if !pair.rang("architect", "spec v2 frozen; cut tickets") || pair.rang("architect-2", "spec v2 frozen; cut tickets") {
			t.Fatal("freeze rang the wrong architect")
		}
		if out := pair.run(pair.agentHome("architect-2"), 0, "whoami"); !strings.Contains(out, qb+" state=open") || strings.Contains(out, qa+" ") || strings.Contains(out, "_pending=") {
			t.Fatalf("architect-2 whoami: %s", out)
		}
		if out := pair.run(pair.agentHome("architect"), 0, "whoami"); !strings.Contains(out, qa+" state=answered") || strings.Contains(out, qb+" ") || !strings.Contains(out, "\ncut_pending=v2") {
			t.Fatalf("architect whoami: %s", out)
		}
		// The second design waits for the first's tickets.
		if out := pair.run(pair.repo, 3, "spec", "freeze", specB); out != "rejected:tickets of v2 not yet cut by architect" {
			t.Fatalf("second architect's freeze: %s", out)
		}
		pair.want("open", "SELECT state FROM item WHERE id=?", qb)
		pair.run(pair.agentHome("architect"), 0, "ticket", "add", pair.designFile("architect", "tickets.toml", rateLimitTickets))
		pair.want("restart_pending:architect=cut", "SELECT group_concat(key||'='||value) FROM kv WHERE key LIKE '%_pending:%'")
	})
}

func (h *harness) restartsQuery() string {
	return "SELECT count(*) FROM log WHERE kind='restart' AND actor=? AND json_extract(detail,'$.reason')=?"
}

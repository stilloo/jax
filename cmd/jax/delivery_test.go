package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/core"
)

func TestSynchronousPromptConsumesDoorbell(t *testing.T) {
	f := passFixture(t)
	head := gitCLI(t, f.repo, "rev-parse", "HEAD")
	scenario := fmt.Sprintf(`[[agent.worker-1.step]]
on='T-2 assigned'
hook='prompt'
cd='{worktree T-2 1}'
run=[['jax','req','start','T-2','--claim','1'],['jax','req','done','T-2','--claim','1','--sha','%s','--ref','18']]
[[agent.worker-1.step]]
on='T-1 assigned'
hook='prompt'
cd='{worktree T-1 1}'
run=[['jax','req','start','T-1','--claim','1'],['jax','req','done','T-1','--claim','1','--sha','%s','--ref','17']]
`, head, head)
	if err := os.WriteFile(filepath.Join(fakeDirCLI(f), "scenario.toml"), []byte(scenario), 0600); err != nil {
		t.Fatal(err)
	}
	db := f.database(t)
	for _, ticket := range []string{"T-2", "T-1"} {
		f.run(t, "", 0, "assign", ticket, "worker-1")
		got, err := core.WorkingIn(db, "worker-1")
		if err != nil || !reflect.DeepEqual(got, []string{ticket}) {
			t.Fatalf("working=%v err=%v want %s", got, err, ticket)
		}
		count := cliValue(t, db, `SELECT count(*) FROM log d JOIN log m ON m.id=json_extract(d.detail,'$.marker')
 WHERE d.kind='delivered' AND d.ticket=? AND m.kind='delivering' AND m.actor=d.actor AND m.ticket=d.ticket
 AND json_extract(m.detail,'$.outbox')=json_extract(d.detail,'$.outbox')
 AND EXISTS(SELECT 1 FROM log h WHERE h.actor=d.actor AND h.kind='hook' AND h.result='prompt' AND h.id>m.id AND h.id<d.id)`, ticket)
		if count != "1" {
			t.Fatalf("synchronous prompt did not fall between marker and success: %s", count)
		}
	}
}

func TestSynchronousPromptIsNotReplayed(t *testing.T) {
	f := passFixture(t)
	scenario := `[[agent.worker-1.step]]
on='T-1 assigned'
hook='prompt'
run=[]
`
	if err := os.WriteFile(filepath.Join(fakeDirCLI(f), "scenario.toml"), []byte(scenario), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "", 0, "assign", "T-1", "worker-1")
	db := f.database(t)
	handle := cliValue(t, db, "SELECT handle FROM agent WHERE name='worker-1'")
	cmd := exec.Command(filepath.Join(filepath.Dir(f.binary), "jax-runtime-fake"), "stop")
	cmd.Env = f.env
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"handle":%q}`, handle))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	f.run(t, "timer", 0, "pass")
	if got := cliValue(t, db, "SELECT count(*) FROM outbox WHERE ticket='T-1'"); got != "1" {
		t.Fatal("consumed doorbell replayed: " + got)
	}
	if got := cliValue(t, db, "SELECT spawn_gen FROM agent WHERE name='worker-1'"); got != "1" {
		t.Fatal("agent did not respawn: " + got)
	}
}

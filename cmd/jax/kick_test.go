package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestCommandsKickThePass checks which commands ask the timer for an early
// pass: an applied write and an idle hook do; reading the inbox, a rejected
// write and other hook events do not.
func TestCommandsKickThePass(t *testing.T) {
	f, key := liveCLIFixture(t)
	db := f.database(t)
	kick := filepath.Join(filepath.Dir(cliValue(t, db, "SELECT file FROM pragma_database_list WHERE name='main'")), "pass.kick")
	kicked := func() bool {
		_, err := os.Stat(kick)
		defer os.Remove(kick)
		return err == nil
	}
	kicked()
	f.run(t, "worker-1", 0, "inbox")
	if kicked() {
		t.Fatal("inbox kicked the pass")
	}
	f.run(t, "worker-1", 3, "ask", "may I?")
	if kicked() {
		t.Fatal("a rejected write kicked the pass")
	}
	rid := "6f1c2d3e-4b5a-4c6d-8e7f-901a2b3c4d5e"
	f.run(t, "", 0, "send", "--rid", rid, "worker-1", "hello")
	if !kicked() {
		t.Fatal("send did not kick the pass")
	}
	f.run(t, "", 0, "send", "--rid", rid, "worker-1", "hello")
	if kicked() {
		t.Fatal("a replayed send kicked the pass")
	}
	home := filepath.Join(f.home, "homes", key, "worker-1")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"session_id": "s", "cwd": home})
	hookCLI(t, f, home, "worker-1", "pre_tool", string(payload))
	if kicked() {
		t.Fatal("a tool hook kicked the pass")
	}
	hookCLI(t, f, home, "worker-1", "stop", string(payload))
	if !kicked() {
		t.Fatal("the idle hook did not kick the pass")
	}
}

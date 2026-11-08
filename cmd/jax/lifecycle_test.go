package main

import "testing"

func TestLifecycleCommandsCLI(t *testing.T) {
	f, _ := liveCLIFixture(t)
	db := f.database(t)
	for _, cmd := range []string{"up", "down", "stop", "start"} {
		args := []string{cmd}
		if cmd == "stop" || cmd == "start" {
			args = append(args, "worker-1")
		}
		f.run(t, "worker-1", 3, args...)
	}
	f.run(t, "", 0, "stop", "worker-1")
	if got := cliValue(t, db, "SELECT desired||'/'||COALESCE(handle,'NULL') FROM agent WHERE name='worker-1'"); got != "stopped/NULL" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "start", "worker-1")
	if got := cliValue(t, db, "SELECT desired||'/'||COALESCE(handle,'NULL') FROM agent WHERE name='worker-1'"); got != "running/NULL" {
		t.Fatal(got)
	}
	f.run(t, "timer", 0, "pass")
	if got := cliValue(t, db, "SELECT spawn_gen FROM agent WHERE name='worker-1' AND handle IS NOT NULL"); got != "1" {
		t.Fatal(got)
	}
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command IN ('stop','start')"); got != "2" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "up")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='up'"); got != "0" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "up")
	if got := cliValue(t, db, "SELECT count(*) FROM log WHERE kind='violation' AND command='up'"); got != "1" {
		t.Fatal(got)
	}
	f.run(t, "", 0, "down")
	if got := cliValue(t, db, "SELECT count(*) FROM agent WHERE handle IS NOT NULL OR desired<>'stopped'"); got != "0" {
		t.Fatal(got)
	}
}

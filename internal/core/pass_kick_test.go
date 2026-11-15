package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// timerHarness runs the real timer loop against a stub jax that logs each
// pass. While a "busy" file exists the stub reports the pass lock as held,
// once, the way a skipped pass does. While a "kick-during" file exists the
// stub writes the kick file during its own run, once, as a command
// committing mid-pass would.
type timerHarness struct {
	t   *testing.T
	dir string
}

func runTimerLoop(t *testing.T, seconds int64, busy bool, kickDuring ...bool) timerHarness {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\necho pass >> '" + filepath.Join(dir, "passes") + "'\n" +
		"if [ -e '" + filepath.Join(dir, "kick-during") + "' ]; then rm -f '" + filepath.Join(dir, "kick-during") + "'; : > '" + filepath.Join(dir, passKickName) + "'; fi\n" +
		"if [ -e '" + filepath.Join(dir, "busy") + "' ]; then rm -f '" + filepath.Join(dir, "busy") + "'; echo 'pass already running'; else echo applied; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "jax"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	for name, on := range map[string]bool{"busy": busy, "kick-during": len(kickDuring) > 0 && kickDuring[0]} {
		if on {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	cmd := exec.CommandContext(ctx, "sh", "-c", timerScript(dir, seconds))
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); cmd.Wait() })
	return timerHarness{t, dir}
}

func (h timerHarness) passes() int {
	data, _ := os.ReadFile(filepath.Join(h.dir, "passes"))
	return strings.Count(string(data), "pass\n")
}

func (h timerHarness) waitFor(n int, within time.Duration) {
	h.t.Helper()
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if h.passes() >= n {
			return
		}
	}
	h.t.Fatalf("passes=%d, want %d within %s", h.passes(), n, within)
}

func (h timerHarness) expect(n int) {
	h.t.Helper()
	if got := h.passes(); got != n {
		h.t.Fatalf("passes=%d, want %d", got, n)
	}
}

func (h timerHarness) kick() {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, passKickName), nil, 0600); err != nil {
		h.t.Fatal(err)
	}
}

func TestTimerKickAfterTheGapStartsAPass(t *testing.T) {
	t.Parallel()
	h := runTimerLoop(t, 60, false)
	h.waitFor(1, 5*time.Second)
	time.Sleep(passKickMinGap*time.Second + time.Second)
	h.expect(1)
	h.kick()
	h.waitFor(2, 2500*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(h.dir, passKickName)); !os.IsNotExist(err) {
		t.Fatalf("kick file survived the pass it triggered: %v", err)
	}
}

func TestTimerKickInsideTheGapWaitsForIt(t *testing.T) {
	t.Parallel()
	h := runTimerLoop(t, 60, false)
	h.waitFor(1, 5*time.Second)
	h.kick()
	time.Sleep(2 * time.Second)
	h.expect(1)
	h.waitFor(2, 3*time.Second)
}

func TestTimerIntervalBoundsTheWait(t *testing.T) {
	t.Parallel()
	h := runTimerLoop(t, 4, false)
	h.waitFor(1, 5*time.Second)
	time.Sleep(2 * time.Second)
	h.expect(1)
	h.waitFor(2, 4*time.Second)
}

func TestTimerKickDuringAPassSurvivesIt(t *testing.T) {
	t.Parallel()
	h := runTimerLoop(t, 60, false, true)
	h.waitFor(2, 6*time.Second)
}

func TestTimerRetriesASkippedPass(t *testing.T) {
	t.Parallel()
	h := runTimerLoop(t, 60, true)
	h.waitFor(2, 6*time.Second)
	time.Sleep(passKickMinGap*time.Second + time.Second)
	h.expect(2)
}

func TestTimerScriptQuotesTheStorePath(t *testing.T) {
	script := timerScript("/tmp/it's here", 120)
	if !strings.Contains(script, `rm -f '/tmp/it'"'"'s here/pass.kick'`) || !strings.Contains(script, "-lt 120 ]") {
		t.Fatal(script)
	}
}

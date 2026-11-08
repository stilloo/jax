package trust

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
)

func fixture(t *testing.T) (map[string]string, string) {
	t.Helper()
	home := t.TempDir()
	for _, key := range []string{"HOME", "JAX_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, filepath.Join(home, key))
		if err := os.MkdirAll(os.Getenv(key), 0700); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"HOME": filepath.Join(home, "agent-home"), "CLAUDE_CONFIG_DIR": filepath.Join(home, "claude"), "CODEX_HOME": filepath.Join(home, "codex")}
	return env, filepath.Join(home, "project /~1~0\"with spaces")
}
func readMap(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if strings.HasSuffix(path, ".toml") {
		_, err = toml.Decode(string(data), &m)
	} else {
		err = json.Unmarshal(data, &m)
	}
	if err != nil {
		t.Fatal(err)
	}
	return m
}
func configPath(cli string, env map[string]string) string {
	if cli == "codex" {
		return filepath.Join(env["CODEX_HOME"], "config.toml")
	}
	return filepath.Join(env["CLAUDE_CONFIG_DIR"], ".claude.json")
}
func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}
func TestEnsureAndReleaseSharedTrust(t *testing.T) {
	for _, cli := range []string{"claude", "codex"} {
		t.Run(cli, func(t *testing.T) {
			env, path := fixture(t)
			file := configPath(cli, env)
			for _, store := range []string{"one", "one", "two"} {
				if err := Ensure(cli, []string{path}, store, env); err != nil {
					t.Fatal(err)
				}
			}
			got := readMap(t, file)
			project := got["projects"].(map[string]any)[path].(map[string]any)
			field, want := "hasTrustDialogAccepted", any(true)
			if cli == "codex" {
				field, want = "trust_level", "trusted"
			}
			if project[field] != want {
				t.Fatal(got)
			}
			journal := readMap(t, filepath.Join(os.Getenv("JAX_HOME"), "trust.json"))
			entries := journal[file].(map[string]any)
			if len(entries) != 1 {
				t.Fatal(journal)
			}
			for _, entry := range entries {
				e := entry.(map[string]any)
				if e["prior"] != nil || !reflect.DeepEqual(e["stores"], []any{"one", "two"}) {
					t.Fatal(e)
				}
			}
			if err := Release("one"); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(readMap(t, file), got) {
				t.Fatal("released another store's trust")
			}
			if err := Release("two"); err != nil {
				t.Fatal(err)
			}
			m := readMap(t, file)
			if ps, ok := m["projects"].(map[string]any); ok {
				if _, ok := ps[path]; ok {
					t.Fatal("trust not removed", m)
				}
			}
			if len(readMap(t, filepath.Join(os.Getenv("JAX_HOME"), "trust.json"))) != 0 {
				t.Fatal("journal entry retained")
			}
			if err := Release("two"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestRestorePriorAndKeepOtherSettings(t *testing.T) {
	for _, cli := range []string{"claude", "codex"} {
		t.Run(cli, func(t *testing.T) {
			env, path := fixture(t)
			file := configPath(cli, env)
			m := map[string]any{"theme": "dark", "projects": map[string]any{path: map[string]any{"extra": "keep", "hasTrustDialogAccepted": false, "trust_level": "untrusted"}, "elsewhere": map[string]any{"keep": true}}}
			var data []byte
			var err error
			if cli == "claude" {
				data, err = json.Marshal(m)
			} else {
				data, err = toml.Marshal(m)
			}
			if err != nil {
				t.Fatal(err)
			}
			put(t, file, string(data))
			if err := Ensure(cli, []string{path}, "one", env); err != nil {
				t.Fatal(err)
			}
			if err := Release("unrelated"); err != nil {
				t.Fatal(err)
			}
			if err := Release("one"); err != nil {
				t.Fatal(err)
			}
			if got := readMap(t, file); !reflect.DeepEqual(got, m) {
				t.Fatalf("got=%#v want=%#v", got, m)
			}
		})
	}
}
func TestEnsureResumesAfterConfigWriteFailure(t *testing.T) {
	env, path := fixture(t)
	file := configPath("claude", env)
	put(t, file, "{}")
	// The journal is written before this injected config write failure.
	original := writeConfig
	writeConfig = func(string, []byte) error { return os.ErrPermission }
	err := Ensure("claude", []string{path}, "one", env)
	writeConfig = original
	if err == nil {
		t.Fatal("write failure ignored")
	}
	journal := readMap(t, filepath.Join(os.Getenv("JAX_HOME"), "trust.json"))
	if len(journal) != 1 {
		t.Fatal(journal)
	}
	if got := readMap(t, file); len(got) != 0 {
		t.Fatal("config changed on failure")
	}
	if err := Ensure("claude", []string{path}, "one", env); err != nil {
		t.Fatal(err)
	}
	if got := readMap(t, file)["projects"].(map[string]any)[path].(map[string]any)["hasTrustDialogAccepted"]; got != true {
		t.Fatal("retry did not apply trust", got)
	}
	if err := Release("one"); err != nil {
		t.Fatal(err)
	}
	if got := readMap(t, file); len(got) != 0 {
		t.Fatal(got)
	}
}
func TestParseFailureLeavesFilesUntouched(t *testing.T) {
	for _, cli := range []string{"claude", "codex"} {
		t.Run(cli, func(t *testing.T) {
			env, path := fixture(t)
			file := configPath(cli, env)
			put(t, file, "not valid [ json = \"")
			before, _ := os.ReadFile(file)
			if err := Ensure(cli, []string{path}, "one", env); err == nil {
				t.Fatal("malformed config accepted")
			}
			after, _ := os.ReadFile(file)
			if string(after) != string(before) {
				t.Fatal("parse failure edited config")
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("JAX_HOME"), "trust.json")); !os.IsNotExist(err) {
				t.Fatal("parse failure edited journal")
			}
		})
	}
}
func TestDefaultConfigPathsAndUnknownCLI(t *testing.T) {
	env, path := fixture(t)
	if err := Ensure("/bin/echo", []string{path}, "one", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("JAX_HOME"), "trust.json")); !os.IsNotExist(err) {
		t.Fatal("unknown CLI edited trust")
	}
	// Explicit empty overrides are the CLIs' HOME-based default configuration.
	env["CODEX_HOME"], env["CLAUDE_CONFIG_DIR"] = "", ""
	for _, cli := range []string{"codex", "claude"} {
		if err := Ensure(cli, []string{path}, "one", env); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join(env["HOME"], ".codex", "config.toml"), filepath.Join(env["HOME"], ".claude.json")} {
		readMap(t, file)
	}
}
func TestTrustLockAcrossProcesses(t *testing.T) {
	if os.Getenv("JAX_TRUST_PROBE") == "1" {
		if ready := os.Getenv("JAX_TRUST_READY"); ready != "" {
			os.WriteFile(ready, nil, 0600)
		}
		if err := Ensure("claude", []string{"/project"}, "one", nil); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	fixture(t)
	lock, err := os.OpenFile(filepath.Join(os.Getenv("JAX_HOME"), "trust.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTrustLockAcrossProcesses$")
	ready := filepath.Join(t.TempDir(), "ready")
	cmd.Env = append(os.Environ(), "JAX_TRUST_PROBE=1", "JAX_TRUST_READY="+ready)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatal("lock probe not started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("did not wait for lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("JAX_HOME"), "trust.json")); !os.IsNotExist(err) {
		t.Fatal("journal written without lock")
	}
	syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		cmd.Process.Kill()
		t.Fatal("did not resume after unlock")
	}
}

func TestReleaseFailureRetainsRecoveryRecord(t *testing.T) {
	env, path := fixture(t)
	file := configPath("codex", env)
	if err := Ensure("codex", []string{path}, "one", env); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(os.Getenv("JAX_HOME"), "trust.json")
	before, _ := os.ReadFile(journalPath)
	config, _ := os.ReadFile(file)
	original := writeConfig
	writeConfig = func(string, []byte) error { return os.ErrPermission }
	err := Release("one")
	writeConfig = original
	if err == nil {
		t.Fatal("release ignored write error")
	}
	after, _ := os.ReadFile(journalPath)
	if string(after) != string(before) {
		t.Fatal("release lost recovery record")
	}
	after, _ = os.ReadFile(file)
	if string(after) != string(config) {
		t.Fatal("failed release edited config")
	}
	put(t, file, "broken = [")
	if err := Release("one"); err == nil {
		t.Fatal("release ignored parse error")
	}
	after, _ = os.ReadFile(journalPath)
	if string(after) != string(before) {
		t.Fatal("parse failure lost journal")
	}
	put(t, file, string(config))
	if err := Release("one"); err != nil {
		t.Fatal(err)
	}
}
func TestTrustLockTimeout(t *testing.T) {
	fixture(t)
	file, err := os.OpenFile(filepath.Join(os.Getenv("JAX_HOME"), "trust.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	cmd := exec.Command(os.Args[0], "-test.run=^TestTrustLockAcrossProcesses$")
	cmd.Env = append(os.Environ(), "JAX_TRUST_PROBE=1")
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	select {
	case err := <-done:
		if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 2 || time.Since(start) < 10*time.Second {
			t.Fatalf("lock timeout: %v after %v", err, time.Since(start))
		}
	case <-time.After(12 * time.Second):
		cmd.Process.Kill()
		t.Fatal("lock exceeded 10s deadline")
	}
}

func TestReleaseSkipsUnheldConfig(t *testing.T) {
	env, path := fixture(t)
	file := configPath("claude", env)
	if err := Ensure("claude", []string{path}, "one", env); err != nil {
		t.Fatal(err)
	}
	put(t, file, "broken json")
	if err := Release("unrelated"); err != nil {
		t.Fatal("release read an unheld config", err)
	}
	data, _ := os.ReadFile(file)
	if string(data) != "broken json" {
		t.Fatal("unheld config edited")
	}
}

func TestAtomicConfigReplacement(t *testing.T) {
	env, _ := fixture(t)
	file := configPath("claude", env)
	old := []byte(`{"value":"` + strings.Repeat("a", 256*1024) + `"}`)
	next := []byte(`{"value":"` + strings.Repeat("b", 256*1024) + `"}`)
	put(t, file, string(old))
	stopAtomicReader := make(chan struct{})
	done := make(chan struct{})
	bad := make(chan int, 1)
	go func() {
		defer close(done)
		for {
			data, err := os.ReadFile(file)
			if err != nil || (!reflect.DeepEqual(data, old) && !reflect.DeepEqual(data, next)) {
				bad <- len(data)
				return
			}
			select {
			case <-stopAtomicReader:
				return
			default:
			}
		}
	}()
	for i := 0; i < 30; i++ {
		data := old
		if i%2 == 0 {
			data = next
		}
		if err := writeConfig(file, data); err != nil {
			t.Fatal(err)
		}
	}
	close(stopAtomicReader)
	<-done
	select {
	case n := <-bad:
		t.Fatalf("reader observed partial config (%d bytes)", n)
	default:
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(file), ".jax-trust-*"))
	if len(leftovers) != 0 {
		t.Fatal("atomic writer left temp files", leftovers)
	}
}

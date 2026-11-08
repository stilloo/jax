package forge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stilloo/jax/contract"
)

func TestReadFailuresAreUnknown(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, mode := range []string{"missing", "failure", "invalid JSON", "invalid state", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(dir, "jax-forge-test")
			os.Remove(path)
			script := "#!/bin/sh\n"
			switch mode {
			case "failure":
				script += "printf '{\"error\":{\"code\":\"forge\",\"message\":\"failed\"}}'; exit 1"
			case "invalid JSON":
				script += "printf bad"
			case "invalid state":
				script += "printf '{\"state\":\"bogus\"}'"
			case "timeout":
				script += "exec /bin/sleep 30"
			}
			if mode != "missing" {
				if err := os.WriteFile(path, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			timeout := 5 * time.Second
			if mode == "timeout" {
				timeout = 30 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			var landed contract.ForgeLandedResp
			if err := Call(ctx, "test", nil, "landed", contract.ForgeLandedReq{}, &landed); err != nil || landed.State != "unknown" || landed.Detail == "" {
				t.Fatalf("landed=%+v err=%v", landed, err)
			}
			var checks contract.ForgeChecksResp
			if err := Call(ctx, "test", nil, "checks", contract.ForgeChecksReq{}, &checks); err != nil || checks.State != "unknown" || checks.Detail == "" {
				t.Fatalf("checks=%+v err=%v", checks, err)
			}
			if err := Call(ctx, "test", nil, "verdict", contract.ForgeVerdictReq{}, nil); err == nil && mode != "invalid state" {
				t.Fatal("verdict failure suppressed")
			}
		})
	}
}
func TestForgeEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\nprintf '{\"state\":\"green\",\"detail\":\"%s\"}' \"$GH_CONFIG_DIR\"\n"
	if err := os.WriteFile(filepath.Join(dir, "jax-forge-git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var response contract.ForgeChecksResp
	if err := Call(context.Background(), "", map[string]string{"GH_CONFIG_DIR": "isolated"}, "checks", contract.ForgeChecksReq{}, &response); err != nil || response.State != "green" || !strings.Contains(response.Detail, "isolated") {
		t.Fatalf("response=%+v %v", response, err)
	}
}

func TestConfiguredTimeout(t *testing.T) {
	if callTimeout != 30*time.Second {
		t.Fatalf("default timeout=%v", callTimeout)
	}
	old := callTimeout
	callTimeout = 40 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "jax-forge-test"), []byte("#!/bin/sh\nexec sleep 2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"landed", "checks", "verdict"} {
		start := time.Now()
		var response any
		switch op {
		case "landed":
			response = &contract.ForgeLandedResp{}
		case "checks":
			response = &contract.ForgeChecksResp{}
		}
		err := Call(context.Background(), "test", nil, op, struct{}{}, response)
		if op == "verdict" && err == nil {
			t.Fatal("verdict timeout suppressed")
		}
		if time.Since(start) > time.Second {
			t.Fatal("configured timeout was not enforced")
		}
		if response != nil {
			data, _ := json.Marshal(response)
			if !strings.Contains(string(data), `"state":"unknown"`) || !strings.Contains(string(data), "deadline exceeded") {
				t.Fatalf("%s", data)
			}
		}
	}
}

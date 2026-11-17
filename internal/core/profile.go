package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/stilloo/jax/internal/store"
)

func profileEnvKey(cli string) string {
	switch cli {
	case "claude":
		return "CLAUDE_CONFIG_DIR"
	case "codex":
		return "CODEX_HOME"
	}
	return ""
}

func profileLoggedIn(home, cli string) (bool, error) {
	file := "auth.json"
	if cli == "claude" {
		file = ".claude.json"
	}
	data, err := os.ReadFile(filepath.Join(home, "profiles", cli, file))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cli == "codex" {
		return true, nil
	}
	var config struct {
		OAuthAccount map[string]any `json:"oauthAccount"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return false, err
	}
	return len(config.OAuthAccount) > 0, nil
}

func (f Factory) checkProfiles() error {
	if !f.Config.IsolateUserConfig {
		return nil
	}
	seen := map[string]bool{}
	for _, a := range f.Config.Agents {
		if len(a.CLI) == 0 {
			continue
		}
		cli := filepath.Base(a.CLI[0])
		if profileEnvKey(cli) == "" || seen[cli] {
			continue
		}
		seen[cli] = true
		ok, err := profileLoggedIn(f.Store.Home, cli)
		if err != nil {
			return err
		}
		if !ok {
			return store.Rejected{Reason: fmt.Sprintf("%s profile is not logged in; run jax auth %s", cli, cli)}
		}
	}
	return nil
}

func (f Factory) Auth(ctx context.Context, actor Actor, cli string, in io.Reader, out, stderr io.Writer) error {
	if ok, _ := Allowed(actor, "auth", PermissionArgs{}); !ok {
		return store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	key := profileEnvKey(cli)
	if key == "" {
		return store.Rejected{Reason: "auth requires claude or codex"}
	}
	binary := cli
	for _, a := range f.Config.Agents {
		if len(a.CLI) > 0 && filepath.Base(a.CLI[0]) == cli {
			binary = a.CLI[0]
			break
		}
	}
	profile := filepath.Join(f.Store.Home, "profiles", cli)
	if err := os.MkdirAll(profile, 0700); err != nil {
		return err
	}
	var args []string
	if cli == "codex" {
		args = []string{"login"}
	} else {
		fmt.Fprintln(out, "Run /login in Claude, then exit to check the profile.")
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = profile
	cmd.Env = append(os.Environ(), key+"="+profile)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, stderr
	runErr := cmd.Run()
	loggedIn, err := profileLoggedIn(f.Store.Home, cli)
	if err != nil {
		return err
	}
	if loggedIn {
		fmt.Fprintf(out, "%s profile is logged in\n", cli)
	} else {
		fmt.Fprintf(out, "%s profile is not logged in; run jax auth %s\n", cli, cli)
	}
	if runErr != nil {
		return runErr
	}
	if !loggedIn {
		return store.Rejected{Reason: cli + " login did not complete"}
	}
	return nil
}

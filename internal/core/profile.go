package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/stilloo/jax/internal/store"
	"github.com/stilloo/jax/internal/trust"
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
	required := map[string]bool{}
	for _, a := range f.Config.Agents {
		if len(a.CLI) > 0 {
			cli := filepath.Base(a.CLI[0])
			if profileEnvKey(cli) != "" {
				required[cli] = true
			}
		}
		if !f.Config.ResidentReviews() && (a.Role == "architect" || a.Role == "dispatcher") {
			required["claude"], required["codex"] = true, true
		}
	}
	for _, cli := range []string{"claude", "codex"} {
		if !required[cli] {
			continue
		}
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

func (f Factory) prepareProfile(ctx context.Context, a AgentConfig) error {
	if !f.Config.IsolateUserConfig {
		return nil
	}
	cause := errors.Join(
		trust.DisablePersonalSkills(f.agentEnvironment(a)),
		trust.ExcludeAncestorClaudeInstructions(f.Store.Home),
	)
	itemCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	itemErr := f.Store.Bookkeep(itemCtx, store.Request{Actor: "pass", Command: "profile config"}, func(tx *store.Tx) error {
		prefix := a.Name + ":"
		if cause == nil {
			_, err := tx.Exec("UPDATE item SET state='answered',answer='profile config succeeded',answered_by=?,answered_at=? WHERE kind='profile_config' AND state='open' AND substr(body,1,instr(body,':'))=?", tx.Actor(), tx.At(), prefix)
			return err
		}
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM item WHERE kind='profile_config' AND state='open' AND substr(body,1,instr(body,':'))=?)", prefix).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
		_, err := addItem(tx, "profile_config", "", prefix+" "+cause.Error(), false)
		return err
	})
	return errors.Join(cause, itemErr)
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

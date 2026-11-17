package core

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/stilloo/jax/contract"
	"github.com/stilloo/jax/internal/trust"
)

func (f Factory) spawnRequest(a AgentConfig, gen int, home string) (contract.SpawnReq, error) {
	env := f.agentEnvironment(a)
	argv := append([]string(nil), a.CLI...)
	cli := ""
	if len(argv) > 0 {
		cli = filepath.Base(argv[0])
	}
	worktrees := filepath.Join(f.Store.Home, "worktrees", f.Store.Key)
	switch cli {
	case "claude":
		// Keep predicted prompts off even when another settings layer enables them.
		env["CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION"] = "false"
		if a.Model != "" {
			argv = append(argv, "--model", a.Model)
		}
		argv = append(argv, "--settings", filepath.Join(f.Store.Home, "stores", f.Store.Key, "hooks", "claude.json"), "--add-dir", worktrees)
	case "codex":
		if a.Model != "" {
			argv = append(argv, "-m", a.Model)
		}
		argv = append(argv, "--dangerously-bypass-hook-trust", "-c", "check_for_update_on_startup=false")
	}
	req := contract.SpawnReq{Name: fmt.Sprintf("jax-%s-%s-g%d", f.Store.Key, a.Name, gen), Cwd: filepath.Join(home, "repo"), Argv: argv, Env: env}
	clis := []string{cli}
	if f.Config.IsolateUserConfig {
		clis = []string{"claude", "codex"}
	}
	for _, target := range clis {
		if err := trust.Ensure(target, []string{home, filepath.Join(home, "repo"), worktrees}, f.Store.Key, env); err != nil {
			return req, err
		}
	}
	return req, nil
}

func (f Factory) agentEnvironment(a AgentConfig) map[string]string {
	env := map[string]string{}
	for k, v := range a.Env {
		env[k] = v
	}
	bin := filepath.Join(f.Store.Home, "bin")
	path, configured := env["PATH"]
	if !configured {
		path = os.Getenv("PATH")
	}
	if !configured || !slices.Contains(filepath.SplitList(path), bin) {
		env["PATH"] = bin
		if path != "" {
			env["PATH"] += string(os.PathListSeparator) + path
		}
	}
	env["JAX_AGENT"], env["JAX_KEY"] = a.Name, f.Store.Key
	env["JAX_HOME"] = f.Store.Home
	if f.Config.IsolateUserConfig {
		env["CLAUDE_CONFIG_DIR"] = filepath.Join(f.Store.Home, "profiles", "claude")
		env["CODEX_HOME"] = filepath.Join(f.Store.Home, "profiles", "codex")
	}
	return env
}

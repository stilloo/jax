package core

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stilloo/jax/internal/clock"
	"github.com/stilloo/jax/internal/store"
)

const defaultPassEvery = "2m"

type Config struct {
	IsolateUserConfig bool              `toml:"isolate_user_config"`
	Branch            string            `toml:"branch"`
	PublishReady      *bool             `toml:"publish_ready"`
	WorktreeSetup     []string          `toml:"worktree_setup"`
	Reviews           string            `toml:"reviews"`
	Forge             string            `toml:"forge"`
	ForgeEnv          map[string]string `toml:"forge_env"`
	Runtime           string            `toml:"runtime"`
	ExportRemote      string            `toml:"export_remote"`
	PassEvery         string            `toml:"pass_every"`
	ScheduleWait      string            `toml:"schedule_wait"`
	AddedTicketCap    *int              `toml:"added_ticket_cap"`
	MaxClaims         int               `toml:"max_claims"`
	TestClock         bool              `toml:"test_clock"`
	Agents            []AgentConfig     `toml:"agent"`
}
type AgentConfig struct {
	Pool       bool              `toml:"pool" json:"-"`
	Name       string            `toml:"name"`
	Role       string            `toml:"role"`
	CLI        []string          `toml:"cli"`
	Family     string            `toml:"family"`
	Model      string            `toml:"model"`
	ProfileDir string            `toml:"profile_dir"`
	Env        map[string]string `toml:"env"`
	// RoleFile replaces the store's role text for this agent; role still
	// decides its permissions and pass rules.
	RoleFile string `toml:"role_file" json:"role_file"`
}

func (c Config) ResidentReviews() bool {
	if c.Reviews != "" {
		return c.Reviews == "resident"
	}
	for _, a := range c.Agents {
		if a.Role == "reviewer" {
			return true
		}
	}
	return false
}

// ResidentReviews returns the mode last accepted by up, or the config default
// for a store that has not applied a mode yet.
func (f Factory) ResidentReviews(q SpecReader) (bool, error) {
	var mode string
	err := q.QueryRow("SELECT value FROM kv WHERE key='review_mode'").Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return f.Config.ResidentReviews(), nil
	}
	return mode == "resident", err
}

func (c Config) Clock() clock.Clock { return clock.Environment{TestClock: c.TestClock} }

func (c Config) Agent(name string) (AgentConfig, bool) {
	for _, a := range c.Agents {
		if a.Name == name {
			return a, true
		}
	}
	return AgentConfig{Name: name}, false
}

func LoadConfig() (Config, error) {
	var config Config
	home, err := store.Home()
	if err != nil {
		return config, err
	}
	meta, err := toml.DecodeFile(filepath.Join(home, "config.toml"), &config)
	if err != nil {
		return config, err
	}
	if keys := meta.Undecoded(); len(keys) != 0 {
		return config, fmt.Errorf("unknown config keys: %v", keys)
	}
	if err := config.validateBranch(); err != nil {
		return config, err
	}
	if len(config.WorktreeSetup) > 0 && strings.TrimSpace(config.WorktreeSetup[0]) == "" {
		return config, fmt.Errorf("worktree_setup requires a command")
	}
	if config.Forge == "" {
		config.Forge = "git"
	}
	if config.Forge != "git" && config.Forge != "github" {
		return config, fmt.Errorf("invalid forge: %s", config.Forge)
	}
	if config.PassEvery == "" {
		config.PassEvery = defaultPassEvery
	}
	if _, err := config.interval(); err != nil {
		return config, err
	}
	if config.ScheduleWait == "" {
		config.ScheduleWait = "10m"
	}
	if _, err := config.scheduleWait(); err != nil {
		return config, err
	}
	if !meta.IsDefined("max_claims") {
		config.MaxClaims = 3
	}
	if config.MaxClaims < 1 {
		return config, fmt.Errorf("max_claims must be at least 1")
	}
	if config.AddedTicketCap != nil && *config.AddedTicketCap < 0 {
		return config, fmt.Errorf("added_ticket_cap must be at least 0")
	}
	schedulers := 0
	concierges := 0
	names := make(map[string]bool)
	families := make(map[string]bool)
	for i := range config.Agents {
		if err := resolveRoleFile(home, &config.Agents[i]); err != nil {
			return config, err
		}
	}
	for _, agent := range config.Agents {
		if agent.Name == "timer" || agent.Name == "pass" {
			return config, fmt.Errorf("reserved agent name: %s", agent.Name)
		}
		if agent.Role != "worker" && agent.Role != "dispatcher" && agent.Role != "architect" && agent.Role != "reviewer" && agent.Role != "scheduler" && agent.Role != "concierge" {
			return config, fmt.Errorf("invalid agent role: %s", agent.Role)
		}
		if agent.Pool && agent.Role != "worker" {
			return config, fmt.Errorf("pool is for workers only: %s", agent.Name)
		}
		if agent.Role == "scheduler" {
			if agent.Name == "human" || agent.Name == "dispatcher" {
				return config, fmt.Errorf("scheduler name %q is reserved for ticket attribution", agent.Name)
			}
			schedulers++
			if schedulers > 1 {
				return config, fmt.Errorf("only one scheduler")
			}
		}
		if agent.Role == "concierge" {
			if agent.Name == "human" {
				return config, fmt.Errorf("concierge name %q is reserved for the human", agent.Name)
			}
			concierges++
			if concierges > 1 {
				return config, fmt.Errorf("only one concierge")
			}
		}
		if names[agent.Name] {
			return config, fmt.Errorf("duplicate agent name: %s", agent.Name)
		}
		names[agent.Name] = true
		if agent.Role == "reviewer" {
			if strings.TrimSpace(agent.Family) == "" {
				return config, fmt.Errorf("reviewer %s needs a family", agent.Name)
			}
			families[agent.Family] = true
		}
	}
	if len(families) > 0 && len(families) < 2 {
		return config, fmt.Errorf("reviewers must cover at least two families")
	}
	if config.Reviews != "" && config.Reviews != "resident" && config.Reviews != "subprocess" {
		return config, fmt.Errorf("invalid reviews: %s", config.Reviews)
	}
	if config.Reviews == "resident" && len(families) == 0 {
		return config, fmt.Errorf("resident reviews needs reviewers")
	}
	return config, nil
}

func resolveRoleFile(home string, agent *AgentConfig) error {
	path := agent.RoleFile
	if path == "" {
		return nil
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		user, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		path = filepath.Join(user, rest)
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(home, path)
	}
	if store.RelativeWithin(filepath.Join(home, "stores"), path) != "" {
		return fmt.Errorf("role_file must not name a store file; edit the store copy instead")
	}
	agent.RoleFile = path
	return nil
}

func (c Config) interval() (time.Duration, error) {
	value := c.PassEvery
	if value == "" {
		value = defaultPassEvery
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < time.Second {
		return 0, fmt.Errorf("pass_every must be at least one second: %s", value)
	}
	return d, nil
}

func (c Config) publishesReady() bool { return c.PublishReady == nil || *c.PublishReady }

func (c Config) validateBranch() error {
	pattern := c.Branch
	if pattern == "" {
		pattern = defaultBranchPattern
	}
	if !strings.Contains(pattern, "{ticket}") {
		return fmt.Errorf("branch must contain {ticket}")
	}
	for _, claim := range []int{1, 2} {
		name := resolveBranch(pattern, "T-1", claim)
		if strings.ContainsAny(name, "{}") {
			return fmt.Errorf("unknown branch placeholder: %s", pattern)
		}
		if !validBranchName(name) {
			return fmt.Errorf("invalid branch pattern: %s", pattern)
		}
	}
	if resolveBranch(pattern, "T-1", 1) == resolveBranch(pattern, "T-1", 2) {
		return fmt.Errorf("branch claims must resolve to different names")
	}
	return nil
}

// Branch names follow Git's ref rules, with the additional branch-name
// restriction against a leading dash.
func validBranchName(name string) bool {
	if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return false
	}
	for _, r := range name {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

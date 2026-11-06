package core

import (
	"fmt"
	"path/filepath"

	"github.com/BurntSushi/toml"
	"github.com/stilloo/jax/internal/clock"
	"github.com/stilloo/jax/internal/store"
)

type Config struct {
	Runtime      string        `toml:"runtime"`
	ExportRemote string        `toml:"export_remote"`
	PassEvery    string        `toml:"pass_every"`
	TestClock    bool          `toml:"test_clock"`
	Agents       []AgentConfig `toml:"agent"`
}
type AgentConfig struct {
	Name       string            `toml:"name"`
	Role       string            `toml:"role"`
	CLI        []string          `toml:"cli"`
	Family     string            `toml:"family"`
	Model      string            `toml:"model"`
	ProfileDir string            `toml:"profile_dir"`
	Env        map[string]string `toml:"env"`
}

func (c Config) Clock() clock.Clock { return clock.Environment{TestClock: c.TestClock} }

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
	for _, agent := range config.Agents {
		if agent.Name == "timer" || agent.Name == "pass" {
			return config, fmt.Errorf("reserved agent name: %s", agent.Name)
		}
	}
	return config, nil
}

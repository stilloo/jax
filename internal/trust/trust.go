// Package trust journals and shares CLI path trust across stores.
package trust

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
)

type entry struct {
	Prior  any      `json:"prior"`
	Stores []string `json:"stores"`
}
type journal map[string]map[string]*entry

var writeConfig = atomicWrite

func location() string {
	if home := os.Getenv("JAX_HOME"); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".jax")
}
func locked(fn func(journal, string) error) error {
	home := location()
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(home, "trust.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK || !time.Now().Before(deadline) {
			return fmt.Errorf("trust lock: %w", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	path := filepath.Join(home, "trust.json")
	records := journal{}
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &records)
	} else if os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		return err
	}
	if records == nil {
		return fmt.Errorf("invalid trust journal")
	}
	return fn(records, path)
}
func atomicWrite(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".jax-trust-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
func writeJournal(records journal, path string) error {
	data, err := json.Marshal(records)
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}
func readConfig(file string) (map[string]any, error) {
	m := map[string]any{}
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if filepath.Ext(file) == ".toml" {
		_, err = toml.Decode(string(data), &m)
	} else {
		err = json.Unmarshal(data, &m)
	}
	if err == nil && m == nil {
		err = fmt.Errorf("config must be an object: %s", file)
	}
	return m, err
}
func encode(file string, m map[string]any) ([]byte, error) {
	if filepath.Ext(file) == ".toml" {
		return toml.Marshal(m)
	}
	return json.Marshal(m)
}
func keys(pointer string) []string {
	parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~")
	}
	return parts
}
func alter(m map[string]any, parts []string, value any) (any, error) {
	key := parts[0]
	if len(parts) == 1 {
		prior := m[key]
		if value == nil {
			delete(m, key)
		} else {
			m[key] = value
		}
		return prior, nil
	}
	child, exists := m[key]
	nested, ok := child.(map[string]any)
	if exists && !ok {
		return nil, fmt.Errorf("trust config %s must be a table", key)
	}
	if !exists {
		nested = map[string]any{}
	}
	prior, err := alter(nested, parts[1:], value)
	if err != nil {
		return nil, err
	}
	if len(nested) == 0 {
		delete(m, key)
	} else {
		m[key] = nested
	}
	return prior, nil
}
func setting(env map[string]string, key string) string {
	if value, ok := env[key]; ok {
		return value
	}
	return os.Getenv(key)
}

func Ensure(cli string, paths []string, store string, env map[string]string) error {
	cli = filepath.Base(cli)
	if cli != "claude" && cli != "codex" {
		return nil
	}
	home := setting(env, "HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	dir, file := setting(env, "CLAUDE_CONFIG_DIR"), ".claude.json"
	if cli == "codex" {
		dir, file = setting(env, "CODEX_HOME"), "config.toml"
		if dir == "" {
			dir = filepath.Join(home, ".codex")
		}
	} else if dir == "" {
		dir = home
	}
	file, err := filepath.Abs(filepath.Join(dir, file))
	if err != nil {
		return err
	}
	return locked(func(records journal, path string) error {
		m, err := readConfig(file)
		if err != nil {
			return err
		}
		if records[file] == nil {
			records[file] = map[string]*entry{}
		}
		for _, project := range paths {
			pointer := "/projects/" + strings.ReplaceAll(strings.ReplaceAll(project, "~", "~0"), "/", "~1")
			var desired any = true
			if cli == "claude" {
				pointer += "/hasTrustDialogAccepted"
			} else {
				pointer += "/trust_level"
				desired = "trusted"
			}
			prior, err := alter(m, keys(pointer), desired)
			if err != nil {
				return err
			}
			e := records[file][pointer]
			if e == nil {
				e = &entry{Prior: prior}
				records[file][pointer] = e
			}
			if !slices.Contains(e.Stores, store) {
				e.Stores = append(e.Stores, store)
			}
		}
		data, err := encode(file, m)
		if err != nil {
			return err
		}
		if err = writeJournal(records, path); err != nil {
			return err
		}
		return writeConfig(file, data)
	})
}
func Release(store string) error {
	return locked(func(records journal, path string) error {
		configs := map[string][]byte{}
		for file, entries := range records {
			held := false
			for _, e := range entries {
				held = held || slices.Contains(e.Stores, store)
			}
			if !held {
				continue
			}
			m, err := readConfig(file)
			if err != nil {
				return err
			}
			changed := false
			for pointer, e := range entries {
				if !slices.Contains(e.Stores, store) {
					continue
				}
				e.Stores = slices.DeleteFunc(e.Stores, func(s string) bool { return s == store })
				if len(e.Stores) > 0 {
					continue
				}
				if _, err := alter(m, keys(pointer), e.Prior); err != nil {
					return err
				}
				delete(entries, pointer)
				changed = true
			}
			if changed {
				data, err := encode(file, m)
				if err != nil {
					return err
				}
				configs[file] = data
			}
			if len(entries) == 0 {
				delete(records, file)
			}
		}
		// Keep the recovery record until all prior values have been restored.
		for file, data := range configs {
			if err := writeConfig(file, data); err != nil {
				return err
			}
		}
		return writeJournal(records, path)
	})
}

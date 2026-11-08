// Package trust journals and shares CLI path trust across stores.
package trust

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/stilloo/jax/internal/store"
)

type entry struct {
	Prior   any       `json:"prior"`
	Stores  []string  `json:"stores"`
	Created []string  `json:"created,omitempty"`
	Text    *textEdit `json:"text,omitempty"`
}
type journal map[string]map[string]*entry

var writeConfig = atomicWrite

func locked(fn func(journal, string) error) error {
	home, err := store.Home()
	if err != nil {
		return err
	}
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
		err = decodeJSON(data, &records)
	} else if os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		return err
	}
	if records == nil {
		return fmt.Errorf("invalid trust journal")
	}
	for _, entries := range records {
		for _, e := range entries {
			if e == nil {
				return fmt.Errorf("invalid trust entry")
			}
		}
	}
	return fn(records, path)
}
func atomicWrite(path string, data []byte) error {
	mode := os.FileMode(0600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	} else {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("dangling config symlink: %s", path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return err
		}
		path = filepath.Join(parent, filepath.Base(path))
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".jax-trust-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = file.Chmod(mode); err == nil {
		_, err = file.Write(data)
	}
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
func setting(env map[string]string, key string) string {
	if value, ok := env[key]; ok {
		return value
	}
	return os.Getenv(key)
}
func configFile(cli string, env map[string]string) (string, error) {
	for _, row := range []struct{ cli, key, dir, file string }{{"claude", "CLAUDE_CONFIG_DIR", "", ".claude.json"}, {"codex", "CODEX_HOME", ".codex", "config.toml"}} {
		if cli == row.cli {
			dir := setting(env, row.key)
			if dir == "" {
				home := setting(env, "HOME")
				if home == "" {
					var err error
					home, err = os.UserHomeDir()
					if err != nil {
						return "", err
					}
				}
				dir = filepath.Join(home, row.dir)
			}
			return filepath.Abs(filepath.Join(dir, row.file))
		}
	}
	return "", nil
}
func Ensure(cli string, paths []string, key string, env map[string]string) error {
	file, err := configFile(filepath.Base(cli), env)
	if err != nil || file == "" {
		return err
	}
	return locked(func(records journal, path string) error {
		d, err := readDocument(file)
		if err != nil {
			return err
		}
		if records[file] == nil {
			records[file] = map[string]*entry{}
		}
		for _, project := range paths {
			leaf := "hasTrustDialogAccepted"
			if d.toml {
				leaf = "trust_level"
			}
			p := pointer(project, leaf)
			e, err := d.ensure(project, records[file][p], records[file])
			if err != nil {
				return err
			}
			records[file][p] = e
			if !slices.Contains(e.Stores, key) {
				e.Stores = append(e.Stores, key)
			}
		}
		data, err := d.bytes()
		if err != nil {
			return err
		}
		if err = writeJournal(records, path); err != nil {
			return err
		}
		return writeConfig(file, data)
	})
}
func Release(key string) error {
	return locked(func(records journal, path string) error {
		configs := map[string][]byte{}
		for file, entries := range records {
			var d *document
			changed := false
			for p, e := range entries {
				if !slices.Contains(e.Stores, key) {
					continue
				}
				if d == nil {
					var err error
					d, err = readDocument(file)
					if err != nil {
						return err
					}
				}
				e.Stores = slices.DeleteFunc(e.Stores, func(s string) bool { return s == key })
				if len(e.Stores) > 0 {
					continue
				}

				if err := d.restore(p, e); err != nil {
					return err
				}
				delete(entries, p)
				changed = true
			}
			if changed {
				data, err := d.bytes()
				if err != nil {
					return err
				}
				configs[file] = data
			}
			if len(entries) == 0 {
				delete(records, file)
			}
		}
		// Keep recovery records until every config restoration has committed.
		for file, data := range configs {
			if err := writeConfig(file, data); err != nil {
				return err
			}
		}
		return writeJournal(records, path)
	})
}

package trust

import (
	"bytes"
	"fmt"
	"path/filepath"
	"sort"
)

// ExcludeAncestorClaudeInstructions keeps personal instructions above the jax
// home out of every Claude invocation using the shared profile.
func ExcludeAncestorClaudeInstructions(home string) error {
	return locked(func(_ journal, _ string) error {
		home, err := filepath.Abs(home)
		if err != nil {
			return err
		}
		real, err := filepath.EvalSymlinks(home)
		if err != nil {
			return err
		}
		file := filepath.Join(home, "profiles", "claude", "settings.json")
		d, err := readDocument(file)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		excludes := make([]any, 0)
		seen := map[string]bool{}
		if value, exists := d.object["claudeMdExcludes"]; exists {
			var ok bool
			excludes, ok = value.([]any)
			if !ok {
				return fmt.Errorf("%s: claudeMdExcludes must be an array of strings", file)
			}
			for _, entry := range excludes {
				path, ok := entry.(string)
				if !ok {
					return fmt.Errorf("%s: claudeMdExcludes must be an array of strings", file)
				}
				seen[path] = true
			}
		}
		var missing []string
		for _, root := range []string{home, real} {
			for dir := root; filepath.Dir(dir) != dir; {
				dir = filepath.Dir(dir)
				for _, name := range []string{"CLAUDE.md", "CLAUDE.local.md", ".claude/CLAUDE.md", ".claude/rules/**"} {
					path := filepath.Join(dir, name)
					if !seen[path] {
						missing = append(missing, path)
						seen[path] = true
					}
				}
			}
		}
		if _, exists := d.object["claudeMdExcludes"]; exists && len(missing) == 0 {
			return nil
		}
		sort.Strings(missing)
		for _, path := range missing {
			excludes = append(excludes, path)
		}
		d.object["claudeMdExcludes"] = excludes
		data, err := d.bytes()
		if err != nil || bytes.Equal(data, d.data) {
			return err
		}
		return atomicWrite(file, data)
	})
}

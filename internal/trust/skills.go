package trust

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

const skillsStart = "\n# BEGIN JAX PERSONAL SKILLS\n"
const skillsEnd = "# END JAX PERSONAL SKILLS\n"

// DisablePersonalSkills edits only the block owned by jax. The trust lock also
// serializes config writes from agents and stores sharing this profile.
func DisablePersonalSkills(env map[string]string) error {
	return locked(func(_ journal, _ string) error {
		file, err := configFile("codex", env)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(file)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		text := string(data)
		start, end := strings.Index(text, skillsStart), strings.Index(text, skillsEnd)
		if start >= 0 || end >= 0 {
			if start < 0 || end < start || strings.Count(text, skillsStart) != 1 || strings.Count(text, skillsEnd) != 1 {
				return fmt.Errorf("invalid jax skills block")
			}
			text = text[:start] + text[end+len(skillsEnd):]
		}
		root := filepath.Join(setting(env, "HOME"), ".agents", "skills")
		if setting(env, "HOME") == "" {
			return fmt.Errorf("HOME is required to discover personal skills")
		}
		var skills []string
		visited := map[string]bool{}
		var walk func(string) error
		walk = func(dir string) error {
			real, err := filepath.EvalSymlinks(dir)
			if os.IsNotExist(err) && dir == root {
				return nil
			}
			if err != nil {
				return err
			}
			if visited[real] {
				return nil
			}
			visited[real] = true
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				path := filepath.Join(dir, entry.Name())
				info, err := os.Stat(path)
				if err != nil {
					return err
				}
				if info.IsDir() {
					if err := walk(path); err != nil {
						return err
					}
				} else if entry.Name() == "SKILL.md" {
					skills = append(skills, path)
				}
			}
			return nil
		}
		if err := walk(root); err != nil {
			return err
		}
		sort.Strings(skills)
		var block strings.Builder
		block.WriteString(skillsStart)
		for _, path := range skills {
			fmt.Fprintf(&block, "[[skills.config]]\npath = %s\nenabled = false\n", strconv.Quote(path))
		}
		block.WriteString(skillsEnd)
		// Keep root settings before the array tables and existing tables after them.
		// Parsing each prefix avoids mistaking a header inside a multiline value.
		at, offset := len(text), 0
		for _, line := range strings.SplitAfter(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "[") {
				var header, prefix map[string]any
				_, headerErr := toml.Decode(line, &header)
				_, prefixErr := toml.Decode(text[:offset+len(line)], &prefix)
				if headerErr == nil && prefixErr == nil {
					at = offset
					break
				}
			}
			offset += len(line)
		}
		result := text[:at] + block.String() + text[at:]
		var valid map[string]any
		if _, err := toml.Decode(result, &valid); err != nil {
			return err
		}
		return atomicWrite(file, []byte(result))
	})
}

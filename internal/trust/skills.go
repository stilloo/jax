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
		base, _, err := splitSkillsBlock(data)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		var config map[string]any
		meta, err := toml.Decode(string(base), &config)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if meta.IsDefined("skills", "config") && meta.Type("skills", "config") != "ArrayHash" {
			return fmt.Errorf("%s: inline skills.config conflicts with jax skill overrides; use [[skills.config]] tables", file)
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
		result := string(base) + block.String()
		var valid map[string]any
		if _, err := toml.Decode(result, &valid); err != nil {
			return err
		}
		return atomicWrite(file, []byte(result))
	})
}

// Keep the owned block outside trust edits so neither edit can consume the
// other's separators. Accept a missing final newline from older trust releases.
func splitSkillsBlock(data []byte) ([]byte, []byte, error) {
	text := string(data)
	begin, finish := strings.TrimPrefix(skillsStart, "\n"), strings.TrimSuffix(skillsEnd, "\n")
	start, end := strings.Index(text, begin), strings.Index(text, finish)
	if start < 0 && end < 0 {
		return data, nil, nil
	}
	if start < 0 || end < start || strings.Count(text, begin) != 1 || strings.Count(text, finish) != 1 {
		return nil, nil, fmt.Errorf("invalid jax skills block")
	}
	stop := end + len(finish)
	if stop < len(text) {
		if text[stop] != '\n' {
			return nil, nil, fmt.Errorf("invalid jax skills block")
		}
		stop++
	}
	block := "\n" + text[start:end] + skillsEnd
	if start > 0 && text[start-1] == '\n' {
		start--
	}
	return []byte(text[:start] + text[stop:]), []byte(block), nil
}

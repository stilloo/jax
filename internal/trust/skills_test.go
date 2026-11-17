package trust

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestPersonalSkillsBlockPreservesConfigAndTrust(t *testing.T) {
	for _, skills := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "populated"}[skills], func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("JAX_HOME", t.TempDir())
			t.Setenv("CODEX_HOME", t.TempDir())
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			root := filepath.Join(os.Getenv("HOME"), ".agents", "skills")
			paths := []string{}
			if skills {
				paths = append(paths, filepath.Join(root, "one", "SKILL.md"), filepath.Join(root, "nested", "two", "SKILL.md"))
				for _, path := range paths {
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("personal"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				linked := t.TempDir()
				if err := os.WriteFile(filepath.Join(linked, "SKILL.md"), []byte("linked"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(linked, filepath.Join(root, "linked")); err != nil {
					t.Fatal(err)
				}
				paths = append(paths, filepath.Join(root, "linked", "SKILL.md"))
			}
			original := "# keep formatting\nmodel = 'chosen'\nnote = '''\n[not_a_table]\n'''\n[features]\nhooks = true\n[[skills.config]]\npath = '/repo/skill/SKILL.md'\nenabled = true\n"
			file := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
			if err := os.WriteFile(file, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				if err := DisablePersonalSkills(nil); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				text := string(data)
				start, end := strings.Index(text, skillsStart), strings.Index(text, skillsEnd)
				without := text[:start] + text[end+len(skillsEnd):]
				if i == 0 && without != original {
					t.Fatalf("modified config: %s", text)
				}
				var config struct {
					Model    string
					Features map[string]bool
					Skills   struct {
						Config []struct {
							Path    string
							Enabled bool
						}
					}
				}
				if _, err := toml.Decode(text, &config); err != nil {
					t.Fatal(err)
				}
				if config.Model != "chosen" || !config.Features["hooks"] || len(config.Skills.Config) != len(paths)+1 {
					t.Fatalf("config=%+v", config)
				}
				for _, path := range paths {
					found := false
					for _, entry := range config.Skills.Config {
						if entry.Path == path && !entry.Enabled {
							found = true
						}
					}
					if !found {
						t.Fatal("personal skill enabled", path)
					}
				}
				if strings.Count(text, skillsStart) != 1 {
					t.Fatal("duplicate block")
				}
				if err := Ensure("codex", []string{"/agent/repo"}, "store", nil); err != nil {
					t.Fatal(err)
				}
				afterTrust, err := os.ReadFile(file)
				if err != nil || !strings.HasSuffix(string(afterTrust), skillsEnd) {
					t.Fatalf("trust displaced skills block: %s %v", afterTrust, err)
				}
			}
			if err := Release("store"); err != nil {
				t.Fatal(err)
			}
			first, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if err := DisablePersonalSkills(nil); err != nil {
				t.Fatal(err)
			}
			second, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if string(first) != string(second) {
				t.Fatal("not idempotent")
			}
			if skills {
				if err := os.Remove(paths[0]); err != nil {
					t.Fatal(err)
				}
				if err := DisablePersonalSkills(nil); err != nil {
					t.Fatal(err)
				}
				data, _ := os.ReadFile(file)
				if strings.Contains(string(data), paths[0]) {
					t.Fatal("removed skill retained")
				}
			}
		})
	}
}

func TestPersonalSkillsMalformedConfigIsPreserved(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("JAX_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	file := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
	for _, text := range []string{"broken = [", skillsStart, "# END JAX PERSONAL SKILLS\n"} {
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if err := DisablePersonalSkills(nil); err == nil {
			t.Fatal("accepted malformed config")
		}
		data, _ := os.ReadFile(file)
		if string(data) != text {
			t.Fatal("modified malformed config")
		}
	}
}

func TestPersonalSkillOverridesComeLast(t *testing.T) {
	for _, key := range []string{"HOME", "JAX_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(key, t.TempDir())
	}
	skill := filepath.Join(os.Getenv("HOME"), ".agents", "skills", "personal", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("personal"), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
	original := "model='chosen'\n[[skills.config]]\npath=" + strconv.Quote(skill) + "\nenabled=true\n[features]\nhooks=true\n"
	if err := os.WriteFile(file, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := DisablePersonalSkills(nil); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(data), original) || !strings.HasSuffix(string(data), skillsEnd) {
			t.Fatalf("config=%s", data)
		}
		var config struct {
			Skills struct {
				Config []struct {
					Path    string
					Enabled bool
				}
			}
		}
		if _, err := toml.Decode(string(data), &config); err != nil {
			t.Fatal(err)
		}
		enabled := true
		for _, entry := range config.Skills.Config {
			if entry.Path == skill {
				enabled = entry.Enabled
			}
		}
		if enabled {
			t.Fatal("personal skill re-enabled by later config")
		}
	}
}

func TestInlineSkillsConfigIsRejectedWithoutEditing(t *testing.T) {
	for _, key := range []string{"HOME", "JAX_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(key, t.TempDir())
	}
	file := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
	for _, original := range []string{"skills.config = []\n", "[skills]\nconfig = []\n", "skills = {config = [{path='personal',enabled=true}]}\n"} {
		if err := os.WriteFile(file, []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
		err := DisablePersonalSkills(nil)
		if err == nil || !strings.Contains(err.Error(), file) || !strings.Contains(err.Error(), "inline skills.config") {
			t.Fatalf("error=%v", err)
		}
		data, _ := os.ReadFile(file)
		if string(data) != original {
			t.Fatalf("config changed: %s", data)
		}
	}
}

func TestSkillsBlockRepairsMissingFinalNewline(t *testing.T) {
	for _, key := range []string{"HOME", "JAX_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(key, t.TempDir())
	}
	file := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
	if err := os.WriteFile(file, []byte(skillsStart+strings.TrimSuffix(skillsEnd, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := DisablePersonalSkills(nil); err != nil {
		t.Fatal(err)
	}
	if err := Ensure("codex", []string{"/one", "/two"}, "store", nil); err != nil {
		t.Fatal(err)
	}
	if err := DisablePersonalSkills(nil); err != nil {
		t.Fatal(err)
	}
	if err := Release("store"); err != nil {
		t.Fatal(err)
	}
	if err := DisablePersonalSkills(nil); err != nil {
		t.Fatal(err)
	}
}

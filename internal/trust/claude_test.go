package trust

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

func expectedClaudeExcludes(roots ...string) []string {
	paths := map[string]bool{}
	for _, root := range roots {
		parts := strings.Split(strings.Trim(root, "/"), "/")
		for count := 0; count < len(parts); count++ {
			dir := "/" + strings.Join(parts[:count], "/")
			for _, name := range []string{"CLAUDE.md", "CLAUDE.local.md", ".claude/CLAUDE.md", ".claude/rules/**"} {
				paths[filepath.Join(dir, name)] = true
			}
		}
	}
	var result []string
	for path := range paths {
		result = append(result, path)
	}
	sort.Strings(result)
	return result
}

func TestClaudeAncestorExcludesPreserveSettings(t *testing.T) {
	for _, linked := range []bool{false, true} {
		for _, existing := range []bool{false, true} {
			name := map[bool]string{false: "directory", true: "symlink"}[linked] + "/" + map[bool]string{false: "new", true: "existing"}[existing]
			t.Run(name, func(t *testing.T) {
				for _, key := range []string{"HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
					t.Setenv(key, t.TempDir())
				}
				base := t.TempDir()
				home := filepath.Join(base, "real", "nested", "jax")
				if err := os.MkdirAll(home, 0700); err != nil {
					t.Fatal(err)
				}
				if linked {
					if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "alias")); err != nil {
						t.Fatal(err)
					}
					home = filepath.Join(base, "alias", "nested", "jax")
				}
				t.Setenv("JAX_HOME", home)
				real, err := filepath.EvalSymlinks(home)
				if err != nil {
					t.Fatal(err)
				}
				want := expectedClaudeExcludes(home, real)
				file := filepath.Join(home, "profiles", "claude", "settings.json")
				var original map[string]any
				if existing {
					data := []byte(`{"theme":"dark","large":9007199254740993,"nested":{"values":[1.2300,true,null]},"claudeMdExcludes":["/human/custom.md","/CLAUDE.md","/human/custom.md"]}`)
					if err := decodeJSON(data, &original); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(file, data, 0600); err != nil {
						t.Fatal(err)
					}
					want = append([]string{"/human/custom.md", "/CLAUDE.md", "/human/custom.md"}, slices.DeleteFunc(want, func(path string) bool { return path == "/CLAUDE.md" })...)
				}
				if err := ExcludeAncestorClaudeInstructions(home); err != nil {
					t.Fatal(err)
				}
				first, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var got struct {
					Excludes []string `json:"claudeMdExcludes"`
				}
				if err := json.Unmarshal(first, &got); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got.Excludes, want) {
					t.Fatalf("excludes=%q want=%q", got.Excludes, want)
				}
				if existing {
					var settings map[string]any
					if err := decodeJSON(first, &settings); err != nil {
						t.Fatal(err)
					}
					delete(original, "claudeMdExcludes")
					delete(settings, "claudeMdExcludes")
					if !reflect.DeepEqual(settings, original) {
						t.Fatalf("settings=%v want=%v", settings, original)
					}
				}
				// Complete settings retain even formatting that jax would not emit.
				formatted := append([]byte("  \n"), first...)
				formatted = append(formatted, '\n')
				if err := os.WriteFile(file, formatted, 0600); err != nil {
					t.Fatal(err)
				}
				before, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if err := ExcludeAncestorClaudeInstructions(home); err != nil {
					t.Fatal(err)
				}
				second, err := os.ReadFile(file)
				if err != nil || string(formatted) != string(second) {
					t.Fatalf("settings changed on repeat: %s %v", second, err)
				}
				after, err := os.Stat(file)
				if err != nil || !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
					t.Fatalf("unchanged settings rewritten: %v", err)
				}
				for _, dir := range []string{os.Getenv("HOME"), os.Getenv("CLAUDE_CONFIG_DIR")} {
					if _, err := os.Stat(filepath.Join(dir, "settings.json")); !os.IsNotExist(err) {
						t.Fatalf("personal config touched: %v", err)
					}
				}
			})
		}
	}
}

func TestClaudeAncestorExcludesRejectInvalidSettings(t *testing.T) {
	for _, key := range []string{"HOME", "JAX_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(key, t.TempDir())
	}
	home := os.Getenv("JAX_HOME")
	file := filepath.Join(home, "profiles", "claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{`{"claudeMdExcludes":null}`, `{"claudeMdExcludes":"custom"}`, `{"claudeMdExcludes":{}}`, `{"claudeMdExcludes":["custom",3]}`, `{"claudeMdExcludes":[true]}`, `null`, `[]`, `{"theme":`, `{} {}`} {
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		err := ExcludeAncestorClaudeInstructions(home)
		if err == nil || !strings.Contains(err.Error(), file) {
			t.Fatalf("settings=%s error=%v", text, err)
		}
		data, readErr := os.ReadFile(file)
		if readErr != nil || string(data) != text {
			t.Fatalf("invalid settings changed: %s %v", data, readErr)
		}
	}
}

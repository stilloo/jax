package trust

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestTrustPreservesConfigSymlinkAndMode(t *testing.T) {
	for _, cli := range []string{"claude", "codex"} {
		t.Run(cli, func(t *testing.T) {
			env, path := fixture(t)
			link := configPath(cli, env)
			target := filepath.Join(t.TempDir(), "real-config")
			initial := "{}"
			if cli == "codex" {
				initial = "# keep\nmodel = 'chosen'\n"
			}
			put(t, target, initial)
			if err := os.Chmod(target, 0640); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			for index, action := range []func() error{func() error { return Ensure(cli, []string{path}, "one", env) }, func() error { return Release("one") }} {
				if err := action(); err != nil {
					t.Fatal(err)
				}
				if index == 0 && mustRead(t, target) == initial {
					t.Fatal("symlink target was not edited")
				}
				info, err := os.Lstat(link)
				if err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("symlink replaced: %v %v", info, err)
				}
				info, err = os.Stat(target)
				if err != nil || info.Mode().Perm() != 0640 {
					t.Fatalf("target mode: %v %v", info, err)
				}
			}
			data, _ := os.ReadFile(target)
			if string(data) != initial {
				t.Fatalf("target not restored: %s", data)
			}
		})
	}
}
func TestTOMLTrustOnlyEditsOwnedLines(t *testing.T) {
	for _, kind := range []string{"replace", "append", "insert", "trusted", "no-final-newline", "empty", "crlf", "crlf-replace", "header-without-newline"} {
		t.Run(kind, func(t *testing.T) {
			env, path := fixture(t)
			file := configPath("codex", env)
			header := "[" + toml.Key{"projects", path}.String() + "]\n"
			original := "# first\nz = 3 # odd order\na = 'last'\n\n[other]\nvalue = 2\n"
			want := ""
			switch kind {
			case "replace":
				original = "# keep\nz=3\n" + header + "  trust_level = 'untrusted' # user spelling\nextra = true\n\n[other]\ny=1\n"
				want = strings.Replace(original, "  trust_level = 'untrusted' # user spelling\n", "trust_level = \"trusted\"\n", 1)
			case "insert":
				original = "# keep\n" + header + "extra = true # keep\n"
				want = strings.Replace(original, header, header+"trust_level = \"trusted\"\n", 1)
			case "trusted":
				original = "# keep\n" + header + "trust_level='trusted' # keep this exact line\n"
				want = original
			case "no-final-newline":
				original = "# keep\nz=3"
			case "empty":
				original = ""
			case "crlf":
				original = strings.ReplaceAll(original, "\n", "\r\n")
			case "crlf-replace":
				original = "# keep\r\n" + strings.ReplaceAll(header, "\n", "\r\n") + "trust_level='untrusted' # keep\r\nextra=true\r\n"
				want = strings.Replace(original, "trust_level='untrusted' # keep\r\n", "trust_level = \"trusted\"\r\n", 1)
			case "header-without-newline":
				original = strings.TrimSuffix(header, "\n")
				want = original + "\ntrust_level = \"trusted\"\n"
			}
			if want == "" {
				prefix := "\n"
				if original != "" && !strings.HasSuffix(original, "\n") {
					prefix = "\n\n"
				}
				want = original + prefix + header + "trust_level = \"trusted\"\n"
			}
			put(t, file, original)
			for i := 0; i < 2; i++ {
				if err := Ensure("codex", []string{path}, "one", env); err != nil {
					t.Fatal(err)
				}
				got, _ := os.ReadFile(file)
				if string(got) != want {
					t.Fatalf("unrelated TOML changed\ngot: %q\nwant:%q", got, want)
				}
			}
			if err := Release("one"); err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(file)
			if string(got) != original {
				t.Fatalf("release changed unrelated TOML\ngot:%q\nwant:%q", got, original)
			}
		})
	}
}
func TestJSONTrustPreservesNumbersEmptyObjectsAndIndentation(t *testing.T) {
	for _, indented := range []bool{false, true} {
		t.Run(map[bool]string{false: "compact", true: "indented"}[indented], func(t *testing.T) {
			env, path := fixture(t)
			file := configPath("claude", env)
			original := `{"big":12345678901234567891,"projects":{},"empty":{}}`
			if indented {
				original = "{\n  \"big\": 12345678901234567891,\n  \"projects\": {},\n  \"empty\": {}\n}\n"
			}
			put(t, file, original)
			for _, action := range []func() error{func() error { return Ensure("claude", []string{path}, "one", env) }, func() error { return Release("one") }} {
				if err := action(); err != nil {
					t.Fatal(err)
				}
				data, _ := os.ReadFile(file)
				if !bytes.Contains(data, []byte("12345678901234567891")) {
					t.Fatalf("number rounded: %s", data)
				}
				trimmed := bytes.TrimSpace(data)
				if bytes.Contains(trimmed, []byte("\n")) != indented {
					t.Fatalf("indentation changed: %s", data)
				}
				if indented && !bytes.Contains(data, []byte("\n  \"big\"")) {
					t.Fatalf("not two-space indentation: %s", data)
				}
			}
			decoder := json.NewDecoder(strings.NewReader(mustRead(t, file)))
			decoder.UseNumber()
			var m map[string]any
			if err := decoder.Decode(&m); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"projects", "empty"} {
				if table, ok := m[key].(map[string]any); !ok || len(table) != 0 {
					t.Fatalf("empty object dropped: %v", m)
				}
			}
		})
	}
}
func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
func TestNullTrustDataRejectedWithoutEdits(t *testing.T) {
	for _, which := range []string{"config", "journal"} {
		t.Run(which, func(t *testing.T) {
			env, path := fixture(t)
			file := configPath("claude", env)
			journal := filepath.Join(os.Getenv("JAX_HOME"), "trust.json")
			put(t, file, "{}")
			if which == "config" {
				put(t, file, "null")
			} else {
				put(t, journal, "null")
			}
			before := mustRead(t, file)
			if err := Ensure("claude", []string{path}, "one", env); err == nil {
				t.Fatal("null accepted")
			}
			if got := mustRead(t, file); got != before {
				t.Fatal("config edited")
			}
			if which == "journal" && mustRead(t, journal) != "null" {
				t.Fatal("journal edited")
			}
		})
	}
}

func TestReleaseRejectsNullConfigEvenWhenShared(t *testing.T) {
	env, path := fixture(t)
	file := configPath("claude", env)
	for _, key := range []string{"one", "two"} {
		if err := Ensure("claude", []string{path}, key, env); err != nil {
			t.Fatal(err)
		}
	}
	journal := filepath.Join(os.Getenv("JAX_HOME"), "trust.json")
	before := mustRead(t, journal)
	put(t, file, "null")
	if err := Release("one"); err == nil {
		t.Fatal("shared release accepted null config")
	}
	if mustRead(t, file) != "null" || mustRead(t, journal) != before {
		t.Fatal("null config failure changed files")
	}
}
func TestTOMLInvalidProjectShapeLeavesFileUntouched(t *testing.T) {
	env, path := fixture(t)
	file := configPath("codex", env)
	original := "# keep\nprojects = 'not a table'\n"
	put(t, file, original)
	if err := Ensure("codex", []string{path}, "one", env); err == nil {
		t.Fatal("overwrote invalid projects shape")
	}
	if mustRead(t, file) != original {
		t.Fatal("invalid project edited")
	}
}

func TestJSONSharedCreatedParentsRestoreOriginalObjects(t *testing.T) {
	for _, original := range []string{`{}`, `{"projects":{}}`} {
		t.Run(original, func(t *testing.T) {
			env, path := fixture(t)
			file := configPath("claude", env)
			put(t, file, original)
			if err := Ensure("claude", []string{path}, "one", env); err != nil {
				t.Fatal(err)
			}
			if err := Ensure("claude", []string{path + "-other"}, "two", env); err != nil {
				t.Fatal(err)
			}
			if err := Release("one"); err != nil {
				t.Fatal(err)
			}
			if err := Release("two"); err != nil {
				t.Fatal(err)
			}
			if got := mustRead(t, file); got != original {
				t.Fatalf("original objects changed: %s want %s", got, original)
			}
		})
	}
}
func TestJSONTrustJournalEscapedPointerBytes(t *testing.T) {
	env, _ := fixture(t)
	file := configPath("claude", env)
	const original = "{}\n"
	put(t, file, original)
	if err := Ensure("claude", []string{"/a/b~c/x"}, "one", env); err != nil {
		t.Fatal(err)
	}
	fileJSON, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(os.Getenv("JAX_HOME"), "trust.json")
	want := `{` + string(fileJSON) + `:{"/projects/~1a~1b~0c~1x/hasTrustDialogAccepted":{"prior":null,"stores":["one"],"created":["/projects","/projects/~1a~1b~0c~1x"]}}}`
	if got := mustRead(t, journal); got != want {
		t.Fatalf("journal bytes changed: got %s want %s", got, want)
	}
	if err := Release("one"); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, file); got != original {
		t.Fatalf("config bytes changed: got %q want %q", got, original)
	}
	if got := mustRead(t, journal); got != "{}" {
		t.Fatalf("journal not empty: %s", got)
	}
}

func TestTOMLHeadersInsideStringsDoNotSelectTrustTable(t *testing.T) {
	env, path := fixture(t)
	file := configPath("codex", env)
	header := "[" + toml.Key{"projects", path}.String() + "]\n"
	original := "note = '''\n" + header + "trust_level='fake'\n'''\n[other]\ntrust_level='elsewhere'\n" + header + "extra=true\n[next]\ntrust_level='also elsewhere'\n"
	put(t, file, original)
	if err := Ensure("codex", []string{path}, "one", env); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(original, header+"extra=true", header+"trust_level = \"trusted\"\nextra=true", 1)
	if got := mustRead(t, file); got != want {
		t.Fatalf("wrong table changed: %q want %q", got, want)
	}
	if err := Release("one"); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, file) != original {
		t.Fatal("unrelated lines changed")
	}
}

func TestTOMLConcurrentUserEditsAreNotOverwritten(t *testing.T) {
	for _, kind := range []string{"line", "table"} {
		t.Run(kind, func(t *testing.T) {
			env, path := fixture(t)
			file := configPath("codex", env)
			initial := "# keep\n"
			if kind == "line" {
				initial += "[" + toml.Key{"projects", path}.String() + "]\ntrust_level = 'untrusted'\n"
			}
			put(t, file, initial)
			if err := Ensure("codex", []string{path}, "one", env); err != nil {
				t.Fatal(err)
			}
			edited := mustRead(t, file)
			if kind == "line" {
				edited = strings.Replace(edited, "trust_level = \"trusted\"", "trust_level = \"trusted\" # user comment", 1)
			} else {
				edited += "extra = 'user setting'\n"
			}
			put(t, file, edited)
			journal := filepath.Join(os.Getenv("JAX_HOME"), "trust.json")
			before := mustRead(t, journal)
			if err := Release("one"); err == nil {
				t.Fatal("release overwrote concurrent user edit")
			}
			if mustRead(t, file) != edited || mustRead(t, journal) != before {
				t.Fatal("conflict edited config or lost recovery record")
			}
		})
	}
}

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestAuthCommandUsesSharedProfileAndFakeCLI(t *testing.T) {
	for _, cli := range []string{"claude", "codex"} {
		for _, result := range []string{"success", "missing login", "cli failure"} {
			t.Run(cli+"/"+result, func(t *testing.T) {
				f := newCLIFixture(t)
				binary := filepath.Join(t.TempDir(), cli)
				marker := filepath.Join(t.TempDir(), "called")
				script := `#!/bin/sh
printf '%s\n%s\n%s\n' "$PWD" "$*" "$CLAUDE_CONFIG_DIR|$CODEX_HOME" > "$JAX_AUTH_CALLED"
case "$JAX_AUTH_RESULT" in
'success')
 if [ "$JAX_AUTH_CLI" = claude ]; then printf '{"oauthAccount":{"emailAddress":"fake@example.invalid"}}' > "$CLAUDE_CONFIG_DIR/.claude.json"; else printf '{}' > "$CODEX_HOME/auth.json"; fi;;
'cli failure') exit 7;;
esac
`
				if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				config := "[[agent]]\nname='worker-1'\nrole='worker'\ncli=[" + strconv.Quote(binary) + "]\n"
				if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
				f.env = append(f.env, "JAX_AUTH_CALLED="+marker, "JAX_AUTH_RESULT="+result, "JAX_AUTH_CLI="+cli)
				code := 0
				if result == "missing login" {
					code = 3
				}
				if result == "cli failure" {
					code = 1
				}
				output := f.run(t, "", code, "auth", cli)
				if !strings.Contains(output, cli+" profile is ") {
					t.Fatal(output)
				}
				data, err := os.ReadFile(marker)
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(string(data), "\n")
				profile := filepath.Join(f.home, "profiles", cli)
				realProfile, err := filepath.EvalSymlinks(profile)
				if err != nil {
					t.Fatal(err)
				}
				if lines[0] != profile && lines[0] != realProfile {
					t.Fatalf("cwd=%q", lines[0])
				}
				want := ""
				if cli == "codex" {
					want = "login"
				}
				if lines[1] != want {
					t.Fatalf("args=%q", lines[1])
				}
				if !strings.Contains(lines[2], profile) {
					t.Fatalf("env=%q", lines[2])
				}
				if err := os.Remove(marker); err != nil {
					t.Fatal(err)
				}
				f.run(t, "worker-1", 3, "auth", cli)
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatal("agent ran interactive auth")
				}
				f.run(t, "", 3, "auth", "other")
			})
		}
	}
}

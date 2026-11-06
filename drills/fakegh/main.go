package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(args []string) error {
	dir := os.Getenv("JAX_FAKE_GH")
	if dir == "" {
		return fmt.Errorf("JAX_FAKE_GH is not set")
	}
	file, err := os.OpenFile(filepath.Join(dir, "prs.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	path := filepath.Join(dir, "prs.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	state := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	if len(args) >= 3 && args[0] == "pr" {
		raw, ok := state[args[2]]
		if !ok {
			return fmt.Errorf("unknown PR: %s", args[2])
		}
		var pr map[string]any
		if err := json.Unmarshal(raw, &pr); err != nil {
			return err
		}
		switch args[1] {
		case "view":
			out, err := exec.Command("git", "--git-dir="+os.Getenv("JAX_FAKE_GH_REMOTE"), "rev-parse", "refs/heads/"+fmt.Sprint(pr["branch"])).CombinedOutput()
			if err != nil {
				return fmt.Errorf("head: %w: %s", err, out)
			}
			pr["headRefOid"] = strings.TrimSpace(string(out))
			if _, ok := pr["statusCheckRollup"]; !ok {
				pr["statusCheckRollup"] = []any{map[string]any{"status": "COMPLETED", "conclusion": pr["checks"]}}
			}
			if sequence, ok := pr["mergeable_sequence"].([]any); ok && len(sequence) > 0 {
				pr["mergeable"] = sequence[0]
				pr["mergeable_sequence"] = sequence[1:]
				state[args[2]], err = json.Marshal(pr)
				if err != nil {
					return err
				}
				saved, err := json.Marshal(state)
				if err != nil {
					return err
				}
				if err := os.WriteFile(path, saved, 0600); err != nil {
					return err
				}
			}
			return json.NewEncoder(os.Stdout).Encode(pr)
		case "edit":
			if len(args) != 5 || args[3] != "--body" {
				return fmt.Errorf("expected --body")
			}
			pr["body"] = args[4]
			state[args[2]], err = json.Marshal(pr)
		default:
			return fmt.Errorf("unsupported pr op")
		}
	} else if len(args) >= 4 && args[0] == "api" && args[1] == "-X" && args[2] == "POST" {
		status := map[string]string{"endpoint": args[3]}
		for i := 4; i+1 < len(args); i += 2 {
			key, value, _ := strings.Cut(args[i+1], "=")
			status[key] = value
		}
		var statuses []map[string]string
		if raw := state["statuses"]; raw != nil {
			if err := json.Unmarshal(raw, &statuses); err != nil {
				return err
			}
		}
		state["statuses"], err = json.Marshal(append(statuses, status))
	} else {
		return fmt.Errorf("unsupported gh call")
	}
	if err != nil {
		return err
	}
	data, err = json.Marshal(state)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

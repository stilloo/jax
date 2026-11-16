package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
	repository, hostname := "", ""
	var filtered []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-R" && i+1 < len(args) {
			i++
			repository = args[i]
		} else if args[i] == "--hostname" && i+1 < len(args) {
			i++
			hostname = args[i]
		} else {
			filtered = append(filtered, args[i])
		}
	}
	original := args
	args = filtered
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
	calls, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	err = json.NewEncoder(calls).Encode(map[string]any{"cwd": cwd, "args": original, "repo": repository, "hostname": hostname, "gh_config_dir": os.Getenv("GH_CONFIG_DIR")})
	calls.Close()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "prs.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	state := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	save := func() error {
		data, err := json.Marshal(state)
		if err != nil {
			return err
		}
		return os.WriteFile(path, data, 0600)
	}
	value := func(flag string) string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag {
				return args[i+1]
			}
		}
		return ""
	}
	remote := os.Getenv("JAX_FAKE_GH_REMOTE")
	git := func(argv ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"--git-dir=" + remote}, argv...)...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git: %w: %s", err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if len(args) >= 3 && args[0] == "repo" {
		switch args[1] {
		case "create":
			if _, err := os.Stat(remote); os.IsNotExist(err) {
				if raw, err := exec.Command("git", "init", "--bare", "--initial-branch=main", "-q", remote).CombinedOutput(); err != nil {
					return fmt.Errorf("%v: %s", err, raw)
				}
			}
			return os.WriteFile(filepath.Join(dir, "repo-created"), []byte(args[2]), 0600)
		case "clone":
			if os.Getenv("JAX_FAKE_GH_REPO_ABSENT") == "1" {
				if _, err := os.Stat(filepath.Join(dir, "repo-created")); err != nil {
					return fmt.Errorf("repo not found")
				}
			}
			if len(args) != 4 {
				return fmt.Errorf("repo clone requires repository and directory")
			}
			if raw, err := exec.Command("git", "clone", "-q", remote, args[3]).CombinedOutput(); err != nil {
				return fmt.Errorf("%v: %s", err, raw)
			}
			if raw, err := exec.Command("git", "-C", args[3], "remote", "set-url", "origin", "git@github.invalid:"+args[2]+".git").CombinedOutput(); err != nil {
				return fmt.Errorf("%v: %s", err, raw)
			}
			return nil
		}
		return fmt.Errorf("unsupported repo op")
	}
	if len(args) >= 2 && args[0] == "pr" && args[1] == "create" {
		head := value("--head")
		if head == "" {
			out, err := exec.Command("git", "symbolic-ref", "--short", "HEAD").CombinedOutput()
			if err != nil {
				return err
			}
			head = strings.TrimSpace(string(out))
		}
		sha, err := git("rev-parse", "refs/heads/"+head)
		if err != nil {
			return err
		}
		number := 1
		for key := range state {
			if n, err := strconv.Atoi(key); err == nil && n >= number {
				number = n + 1
			}
		}
		state[strconv.Itoa(number)], err = json.Marshal(map[string]any{"branch": head, "state": "OPEN", "body": value("--body"), "title": value("--title"), "headRefOid": sha, "checks": "SUCCESS", "mergeable": "MERGEABLE"})
		if err != nil {
			return err
		}
		if err := save(); err != nil {
			return err
		}
		fmt.Printf("https://github.invalid/%s/pull/%d\n", repository, number)
		return nil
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
		branch := fmt.Sprint(pr["branch"])
		if pr["state"] != "MERGED" || pr["headRefOid"] == nil {
			if head, err := git("rev-parse", "refs/heads/"+branch); err == nil {
				pr["headRefOid"] = head
			} else if pr["headRefOid"] == nil {
				return err
			}
		}
		switch args[1] {
		case "view":
			fields := value("--json")
			if pr["state"] == "MERGED" && pr["mergeCommit"] == nil {
				pr["mergeCommit"] = map[string]any{"oid": pr["headRefOid"]}
			}
			if strings.Contains(fields, "state") {
				if n, ok := pr["landed_errors"].(float64); ok && n > 0 {
					pr["landed_errors"] = n - 1
					state[args[2]], _ = json.Marshal(pr)
					if err := save(); err != nil {
						return err
					}
					return fmt.Errorf("simulated landed failure")
				}
			}
			if _, ok := pr["statusCheckRollup"]; !ok {
				pr["statusCheckRollup"] = []any{map[string]any{"status": "COMPLETED", "conclusion": pr["checks"]}}
			}
			if strings.Contains(fields, "mergeable") {
				if seq, ok := pr["mergeable_sequence"].([]any); ok && len(seq) > 0 {
					pr["mergeable"], pr["mergeable_sequence"] = seq[0], seq[1:]
				}
			}
			state[args[2]], err = json.Marshal(pr)
			if err != nil {
				return err
			}
			if err := save(); err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(pr)
		case "edit":
			pr["body"] = value("--body")
		case "merge":
			target, err := git("symbolic-ref", "HEAD")
			if err != nil {
				return err
			}
			merged := fmt.Sprint(pr["headRefOid"])
			if slices.Contains(args, "--squash") {
				base, err := git("rev-parse", target)
				if err != nil {
					return err
				}
				tree, err := git("rev-parse", merged+"^{tree}")
				if err != nil {
					return err
				}
				merged, err = git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit-tree", tree, "-p", base, "-m", "squash PR "+args[2])
				if err != nil {
					return err
				}
			}
			if _, err := git("update-ref", target, merged); err != nil {
				return err
			}
			pr["state"] = "MERGED"
			pr["mergeCommit"] = map[string]any{"oid": merged}
		case "close":
			if pr["state"] == "MERGED" {
				return fmt.Errorf("pull request already merged")
			}
			pr["state"] = "CLOSED"
		default:
			return fmt.Errorf("unsupported pr op")
		}
		if args[1] == "merge" || args[1] == "close" {
			for _, arg := range args {
				if arg == "--delete-branch" {
					if _, err := git("update-ref", "-d", "refs/heads/"+branch); err != nil {
						return err
					}
				}
			}
		}
		state[args[2]], err = json.Marshal(pr)
	} else if len(args) == 2 && args[0] == "api" && strings.Contains(args[1], "/compare/") {
		_, commits, _ := strings.Cut(args[1], "/compare/")
		base, head, ok := strings.Cut(commits, "...")
		if !ok {
			return fmt.Errorf("compare requires base...head")
		}
		ancestor, err := git("merge-base", "--", base, head)
		if err != nil {
			return err
		}
		base, err = git("rev-parse", "--verify", base+"^{commit}")
		if err != nil {
			return err
		}
		head, err = git("rev-parse", "--verify", head+"^{commit}")
		if err != nil {
			return err
		}
		status := "diverged"
		switch {
		case base == head:
			status = "identical"
		case ancestor == base:
			status = "ahead"
		case ancestor == head:
			status = "behind"
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"status": status})
	} else if len(args) >= 4 && args[0] == "api" && args[1] == "-X" && args[2] == "POST" {
		status := map[string]string{"endpoint": args[3]}
		for i := 4; i+1 < len(args); i += 2 {
			key, val, _ := strings.Cut(args[i+1], "=")
			status[key] = val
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
	return save()
}

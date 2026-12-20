package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/stilloo/jax/internal/core"
)

const (
	ExitApplied = 0
	ExitUsage   = 5
)

type command struct {
	name, usage          string
	min, max             int
	strings, ints, bools string
	write                bool
}

var commands = []command{
	{"auth", "<claude|codex>", 1, 1, "", "", "", false},
	{"peek", "<agent> [--lines n]", 1, 1, "", "lines", "", false},
	{"send", "<agent> <text> [--expect 30m] [--reply-to M-k] [--ticket T] [--urgent]", 2, 2, "expect,reply-to,ticket", "", "urgent", true},
	{"inbox", "[--all]", 0, 0, "", "", "all", true},
	{"ask", "<question> [--urgent] [--option <text>]...", 1, 1, "", "", "urgent", true},
	{"taste promote", "<line-id> T<n>", 2, 2, "", "", "", true}, {"taste strike", "T<n>", 1, 1, "", "", "", true},
	{"req blocked", "<ticket> --claim n <why>", 2, 2, "", "claim", "", true},
	{"up", "", 0, 0, "", "", "", true}, {"down", "", 0, 0, "", "", "", true},
	{"stop", "<agent>", 1, 1, "", "", "", true}, {"start", "<agent>", 1, 1, "", "", "", true},
	{"spec freeze", "<file> [--tickets <file>]", 1, 1, "tickets", "", "", true},
	{"spec propose", "--patch F --tickets T-3,T-5 <why>", 1, 1, "patch,tickets,reopens", "", "clarify", true},
	{"spec accept", "<item>", 1, 1, "", "", "", true},
	{"spec reject", "<item> <why>", 2, 2, "", "", "", true},
	{"ticket add", "<file> [--replaces T]", 1, 1, "replaces", "", "", true},
	{"assign", "<ticket> <agent> [--reassign]", 2, 2, "", "", "reassign", true},
	{"req start", "<ticket> --claim n", 1, 1, "", "claim", "", true},
	{"req done", "<ticket> --claim n --sha S --ref R", 1, 1, "sha,ref", "claim", "", true},
	{"req needs-user", "<ticket> --claim n <question> [--urgent] [--option <text>]...", 2, 2, "", "claim", "urgent", true},
	{"req reread", "<ticket> --claim n --version v", 1, 1, "", "claim,version", "", true},
	{"pass", "", 0, 0, "", "", "", true},
	{"needs-you", "[--json]", 0, 0, "", "", "json", false},
	{"decide", "<ticket> <text>", 2, 2, "", "", "", true},
	{"ack", "<item|all>", 1, 1, "", "", "", true},
	{"answer", "<item> <text> [--why <reason>] [--source <where>]", 2, 2, "why,source,rule", "", "", true},
	{"review request", "[<ticket> --head S | --spec path --commit S] --round n [--per-family k] [--lens name]...", 0, 1, "head,spec,commit", "round,per-family", "", true},
	{"review early", "<ticket> [--family f]", 1, 1, "family", "", "", true},
	{"review post", "<RV> --claim n --file path", 1, 1, "file", "claim", "", true},
	{"review show", "<RS|RV>", 1, 1, "", "", "", false},
	{"review cancel", "<RS>", 1, 1, "", "", "", true},
	{"review waive", "<RS> --family f --reason text", 1, 1, "family,reason", "", "", true},
	{"review", "<ticket> --claim n --spec-version v --head S --round r --file F", 1, 1, "head,file", "claim,spec-version,round", "", true},
	{"runtime check", "<name>", 1, 1, "", "", "", false},
	{"forge check", "<git|github> [--repo owner/name]", 1, 1, "repo", "", "", false},
	{"ready", "<ticket>", 1, 1, "", "", "", false},
	{"whoami", "", 0, 0, "", "", "", false},
	{"list", "[<ticket>]", 0, 1, "", "", "", false},
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func usage(w io.Writer, prefix string) {
	fmt.Fprintln(w, "Usage: jax [--rid <uuid>] <command> [flags]")
	for _, c := range commands {
		if strings.HasPrefix(c.name, prefix) {
			fmt.Fprintf(w, "  %-16s %s\n", c.name, c.usage)
		}
	}
	fmt.Fprintln(w, "\nGlobal flag: --rid <uuid> (write commands)")
}

func run(args []string, out, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "__echo-agent" {
		return echoCommand(args[1:], os.Stdin, out, stderr)
	}
	if len(args) > 0 && args[0] == "__hook" {
		return hookCommand(args[1:], os.Stdin, stderr)
	}
	var globals []string
	var name string
	// Global flags may precede either word of a grouped command.
	for {
		for len(args) > 0 && (args[0] == "--rid" || strings.HasPrefix(args[0], "--rid=")) {
			token := args[0]
			globals, args = append(globals, token), args[1:]
			if token == "--rid" {
				if len(args) == 0 {
					usage(stderr, "")
					return ExitUsage
				}
				globals, args = append(globals, args[0]), args[1:]
			}
		}
		if len(args) == 0 {
			usage(stderr, name)
			return ExitUsage
		}
		if args[0] == "--help" || args[0] == "-h" {
			usage(out, name)
			return ExitApplied
		}
		if name != "" {
			name += " "
		}
		name, args = name+args[0], args[1:]
		if name == "review" {
			first := 0
			for first < len(args) {
				if args[first] == "--rid" && first+1 < len(args) {
					first += 2
				} else if strings.HasPrefix(args[first], "--rid=") {
					first++
				} else {
					break
				}
			}
			if first < len(args) && (args[first] == "request" || args[first] == "early" || args[first] == "post" || args[first] == "show" || args[first] == "cancel" || args[first] == "waive") {
				globals = append(globals, args[:first]...)
				name, args = name+" "+args[first], args[first+1:]
			}
		}
		if name != "spec" && name != "ticket" && name != "req" && name != "forge" && name != "runtime" && name != "taste" {
			break
		}
	}
	for _, c := range commands {
		if c.name == name {
			return c.run(append(globals, args...), out, stderr)
		}
	}
	fmt.Fprintf(stderr, "unknown command: %s\n", name)
	usage(stderr, "")
	return ExitUsage
}

func (c command) run(args []string, out, stderr io.Writer) int {
	var parsed bytes.Buffer
	fs := flag.NewFlagSet(c.name, flag.ContinueOnError)
	fs.SetOutput(&parsed)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: jax %s %s\n", c.name, c.usage)
		fs.PrintDefaults()
	}
	if c.write {
		fs.String("rid", "", "request UUID for replay")
	}
	for _, name := range strings.Split(c.strings, ",") {
		if name != "" {
			fs.String(name, "", name+" value")
		}
	}
	for _, name := range strings.Split(c.ints, ",") {
		if name != "" {
			value := 0
			if c.name == "peek" && name == "lines" {
				value = 40
			}
			if c.name == "review request" && name == "per-family" {
				value = 1
			}
			fs.Int(name, value, name+" number")
		}
	}
	for _, name := range strings.Split(c.bools, ",") {
		if name != "" {
			fs.Bool(name, false, "include "+name)
		}
	}
	var options []string
	if c.name == "review request" {
		fs.Func("lens", "review lens (repeatable)", func(s string) error { options = append(options, s); return nil })
	}
	if c.name == "req needs-user" || c.name == "ask" {
		fs.Func("option", "suggested answer (repeatable)", func(s string) error { options = append(options, s); return nil })
	}
	// Parse one flag at a time so -- terminates flags even after positional arguments.
	var positional []string
	detail := strings.Join(args, " ")
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			positional = append(positional, args[1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional, args = append(positional, arg), args[1:]
			continue
		}
		n := 1
		name, _, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !inline && strings.Contains(","+c.strings+","+c.ints+",rid,option,lens,", ","+name+",") {
			n = min(2, len(args))
		}
		if err := fs.Parse(args[:n]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				io.Copy(out, &parsed)
				return ExitApplied
			}
			io.Copy(stderr, &parsed)
			return ExitUsage
		}
		args = args[n:]
	}
	fs.Parse(append([]string{"--"}, positional...))
	usageError := func() int {
		fs.SetOutput(stderr)
		fs.Usage()
		return ExitUsage
	}
	seen := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { seen[f.Name] = true })
	for _, name := range strings.Split(c.strings+","+c.ints, ",") {
		if name != "" && c.name != "answer" && c.name != "review early" && c.name != "forge check" && c.name != "send" && c.name != "peek" && c.name != "ticket add" && !(c.name == "spec freeze" && name == "tickets") && !(c.name == "spec propose" && name == "reopens") && !(c.name == "review request" && name != "round") && !seen[name] {
			fmt.Fprintf(stderr, "missing required flag: --%s\n", name)
			return usageError()
		}
	}
	if fs.NArg() < c.min || fs.NArg() > c.max || c.name == "forge check" && fs.Arg(0) == "git" && seen["repo"] {
		return usageError()
	}
	if c.name == "review request" && (fs.NArg() == 0 && (!seen["spec"] || !seen["commit"] || seen["head"]) || fs.NArg() == 1 && (!seen["head"] || seen["spec"] || seen["commit"])) {
		return usageError()
	}
	if c.name == "ready" && !core.ValidTicketID(fs.Arg(0)) {
		fmt.Fprintln(stderr, "invalid ticket id:", fs.Arg(0))
		return usageError()
	}
	return executeCommand(c.name, fs, options, detail, out, stderr)
}

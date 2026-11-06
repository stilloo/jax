package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	ExitApplied  = 0
	ExitRejected = 3
	ExitNotFound = 4
	ExitUsage    = 5
	ExitOther    = 1
)

type command struct {
	name, usage          string
	min, max             int
	strings, ints, bools string
	write                bool
}

var commands = []command{
	{"spec freeze", "<file>", 1, 1, "", "", "", true},
	{"spec propose", "--patch F --tickets T-3,T-5 <why>", 1, 1, "patch,tickets", "", "", true},
	{"spec accept", "<item>", 1, 1, "", "", "", true},
	{"spec reject", "<item> <why>", 2, 2, "", "", "", true},
	{"ticket add", "<file>", 1, 1, "", "", "", true},
	{"assign", "<ticket> <agent>", 2, 2, "", "", "", true},
	{"req start", "<ticket> --claim n", 1, 1, "", "claim", "", true},
	{"req done", "<ticket> --claim n --sha S --pr P", 1, 1, "sha", "claim,pr", "", true},
	{"req needs-user", "<ticket> --claim n <question> [--urgent] [--option <text>]...", 2, 2, "", "claim", "urgent", true},
	{"req reread", "<ticket> --claim n --version v", 1, 1, "", "claim,version", "", true},
	{"pass", "", 0, 0, "", "", "", true},
	{"needs-you", "[--json]", 0, 0, "", "", "json", false},
	{"answer", "<item> <text> [--why <reason>] [--source <where>]", 2, 2, "why,source", "", "", true},
	{"review", "<ticket> --claim n --spec-version v --head S --round r --file F", 1, 1, "head,file", "claim,spec-version,round", "", true},
	{"ready", "<pr>", 1, 1, "", "", "", false},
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
		if name != "spec" && name != "ticket" && name != "req" {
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
			fs.Int(name, 0, name+" number")
		}
	}
	for _, name := range strings.Split(c.bools, ",") {
		if name != "" {
			fs.Bool(name, false, "include "+name)
		}
	}
	var options []string
	if c.name == "req needs-user" {
		fs.Func("option", "suggested answer (repeatable)", func(s string) error { options = append(options, s); return nil })
	}
	if err := fs.Parse(interspersed(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			io.Copy(out, &parsed)
			return ExitApplied
		}
		io.Copy(stderr, &parsed)
		return ExitUsage
	}
	seen := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { seen[f.Name] = true })
	for _, name := range strings.Split(c.strings+","+c.ints, ",") {
		if name != "" && c.name != "answer" && !seen[name] {
			fmt.Fprintf(stderr, "missing required flag: --%s\n", name)
			fs.SetOutput(stderr)
			fs.Usage()
			return ExitUsage
		}
	}
	if fs.NArg() < c.min || fs.NArg() > c.max {
		fs.SetOutput(stderr)
		fs.Usage()
		return ExitUsage
	}
	if c.name == "ready" {
		if _, err := strconv.Atoi(fs.Arg(0)); err != nil {
			fmt.Fprintln(stderr, "invalid PR:", err)
			fs.SetOutput(stderr)
			fs.Usage()
			return ExitUsage
		}
	}
	if strings.HasPrefix(c.name, "spec ") || strings.HasPrefix(c.name, "req ") || c.name == "assign" || c.name == "ticket add" || c.name == "answer" || c.name == "pass" || c.name == "review" || !c.write {
		return executeCommand(c.name, fs, options, strings.Join(args, " "), out, stderr)
	}
	fmt.Fprintf(stderr, "not implemented: %s\n", c.name)
	return ExitUsage
}

// interspersed preserves flag values while allowing flags after positional arguments.
func interspersed(fs *flag.FlagSet, args []string) []string {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		flags = append(flags, arg)
		name, _, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		f := fs.Lookup(name)
		if f == nil || hasValue {
			continue
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		if i+1 == len(args) {
			return flags
		}
		i++
		flags = append(flags, args[i])
	}
	return append(append(flags, "--"), positional...)
}

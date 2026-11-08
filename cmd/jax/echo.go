package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func echoCommand(args []string, in io.Reader, out, stderr io.Writer) int {
	fs := flag.NewFlagSet("__echo-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	code := fs.Int("exit", 0, "exit code")
	headless := fs.Bool("headless", false, "exit without input")
	delay := fs.Int("delay", 0, "delay before exit in seconds")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *delay < 0 {
		return ExitUsage
	}
	fmt.Fprintf(out, "agent: %d\n", os.Getpid())
	if !*headless {
		// The runtime must remove this child, even after interrupts or PTY closure.
		signal.Ignore(os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		cmd := exec.Command("sleep", "3600")
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(out, "child: %d\n", cmd.Process.Pid)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	if *headless {
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(*delay) * time.Second):
		}
		return *code
	}
	fmt.Fprint(out, "echo> ")
	lines := make(chan string)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(in)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return 0
		case line, ok := <-lines:
			if !ok || line == "exit" {
				return *code
			}
			if strings.TrimSpace(line) == "sleep 3" {
				fmt.Fprintln(out, "busy")
				select {
				case <-ctx.Done():
					return 0
				case <-time.After(3 * time.Second):
				}
				fmt.Fprintln(out, "awake")
			}
			fmt.Fprintf(out, "echo: %s\necho> ", line)
		}
	}
}

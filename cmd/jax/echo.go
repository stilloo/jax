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
	child := fs.Bool("child", false, "sleeping child")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *delay < 0 {
		return ExitUsage
	}
	if *child {
		time.Sleep(time.Hour)
		return 0
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	cmd := exec.Command(binary, "__echo-agent", "--child")
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	fmt.Fprintf(out, "agent: %d\nchild: %d\n", os.Getpid(), cmd.Process.Pid)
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

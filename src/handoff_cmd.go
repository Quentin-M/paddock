package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/Quentin-M/paddock/handoff"
	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/sys"
)

const handoffUsage = `usage: paddock handoff tool|restore [--text]   (hook payload on stdin)
  tool      after a tool call: once the context nears compaction, ask for the handoff files
  restore   after a compaction: print the handoff and initiative files`

// handoffCmd runs from agent hooks, so a failure is reported and the agent goes on.
func handoffCmd(env sys.Env, argv []string) (int, error) {
	if len(argv) == 0 || (argv[0] != "tool" && argv[0] != "restore") {
		return 2, errors.New(handoffUsage)
	}
	fs := flag.NewFlagSet("handoff "+argv[0], flag.ContinueOnError)
	plain := fs.Bool("text", false, "print bare text, not hook JSON")
	if err := fs.Parse(argv[1:]); err != nil {
		return 2, err
	}
	if err := handoffHook(stateDir(env), argv[0], *plain); err != nil {
		fmt.Fprintln(os.Stderr, "paddock handoff "+argv[0]+":", err)
	}
	return 0, nil
}

func handoffHook(state, cmd string, plain bool) error {
	in, err := handoff.Read(os.Stdin)
	if err != nil {
		return err
	}
	if cmd == "tool" {
		text, err := handoff.Tool(state, in)
		if err != nil {
			return err
		}
		return memory.WriteHook(os.Stdout, "PostToolUse", text, plain)
	}
	text, err := handoff.Restore(state, in)
	if err != nil {
		return err
	}
	return memory.WriteHook(os.Stdout, "SessionStart", text, plain)
}

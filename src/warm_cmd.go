package main

import (
	"os"

	"github.com/Quentin-M/paddock/sys"
	"github.com/Quentin-M/paddock/warm"
)

// warmCmd is `paddock warm`: Claude Code's Stop, UserPromptSubmit and SessionEnd hooks, and the
// detached timer and quiet pass they spawn. A hook never fails the session: warm.Run exits 0.
func warmCmd(env sys.Env, argv []string) (int, error) {
	self, err := os.Executable()
	if err != nil {
		return 1, err
	}
	return warm.Runner{Env: env, State: stateDir(env), Self: self, Stdin: os.Stdin}.Run(argv), nil
}

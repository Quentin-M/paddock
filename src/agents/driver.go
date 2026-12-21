// Package agents renders each coding agent's config into the state dir and builds its command
// line. An agent is one file holding a Driver that registers itself from init(); the launcher,
// its flags and the sandbox grants all come from the registry, so adding an agent touches
// nothing else.
//
//	claude.go omp.go ─▶ Register ─▶ Flagged("--omp") ─▶ Prepare ─▶ Plan
package agents

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/sys"
)

// Ctx is what a driver renders from and launches with.
type Ctx struct {
	Root   string         // harness checkout, the base layer (HARNESS_ROOT)
	State  string         // $HARNESS_STATE
	Cwd    string         // where the user launched
	Layers *config.Layers // lowest precedence first
	Models *config.Models // catalog, roles, gateway
	Env    sys.Env        // launch env; drivers set their config dirs here
	Sys    *sys.Sys       // binaries, and the env paddock started with
}

// Self is the paddock binary that hooks call back into.
func (c *Ctx) Self() string { return filepath.Join(c.State, "bin", "paddock") }

// Mode is what keeps the agent from doing harm.
type Mode int

const (
	Sandboxed Mode = iota // the sandbox: the agent asks for nothing
	Prompted              // the agent's own approvals
	Judged                // the local judge gates every command
)

func (m Mode) String() string { return [...]string{"sandboxed", "prompted", "judged"}[m] }

// Spec is everything the launcher knows of an agent without running it.
type Spec struct {
	Name  string
	Flags []string // launcher flags that pick it
	Bin   string   // binary looked up on PATH
	// ModelFlag passes --model through models.yaml roles; "" drops --model for an agent that
	// keeps its own model config.
	ModelFlag string
	// Modes are the agent's flags per mode, put before the user's args. A mode with no entry
	// adds nothing; Judged takes the gate extension from Judge.
	Modes map[Mode][]string
	Judge func(extension string) []string // nil: the agent cannot load the judge
	// Protected are entries the agent loads at startup: relative to its Home, or ~/ for the
	// user's home. They stay read-only in the sandbox, so nothing inside plants a hook, setting
	// or key command that runs outside later.
	Protected []string
	Env       []string // variables Env sets, let into the sandbox
	Hosts     []string // what its own logins reach, beside the gateway
	// Sockets are the directories its sessions message each other through, opened to a sandbox
	// whose policy sets claude.messaging.
	Sockets []string
}

// Driver is one agent. Embed Base for the steps an agent does not need.
type Driver interface {
	Spec() Spec
	// Home is the agent's own config dir, where Sync renders; "" for an agent with none.
	Home(ctx *Ctx) string
	// Sync renders config under Home. Idempotent; launches take turns on a lock.
	Sync(ctx *Ctx) error
	// Env points the launch env at the rendered config.
	Env(ctx *Ctx) error
	// Args rewrites the user's args, e.g. to find a session another store wrote.
	Args(ctx *Ctx, args []string) ([]string, error)
}

// Base is a driver with nothing to render, no env and args passed as given.
type Base struct{}

func (Base) Home(*Ctx) string                             { return "" }
func (Base) Sync(*Ctx) error                              { return nil }
func (Base) Env(*Ctx) error                               { return nil }
func (Base) Args(_ *Ctx, args []string) ([]string, error) { return args, nil }

var drivers []Driver

// Register adds an agent; call it from the agent file's init().
func Register(d Driver) {
	drivers = append(drivers, d)
	slices.SortFunc(drivers, func(a, b Driver) int { return strings.Compare(a.Spec().Name, b.Spec().Name) })
}

// All lists the agents by name.
func All() []Driver { return drivers }

// DefaultName is the agent paddock launches when neither a flag nor HARNESS_DEFAULT names one.
const DefaultName = "omp"

// Named is the agent called name.
func Named(name string) (Driver, bool) {
	for _, d := range drivers {
		if d.Spec().Name == name {
			return d, true
		}
	}
	return nil, false
}

// Flagged is the agent a launcher flag picks.
func Flagged(flag string) (Driver, bool) {
	for _, d := range drivers {
		if slices.Contains(d.Spec().Flags, flag) {
			return d, true
		}
	}
	return nil, false
}

package eval

import _ "embed"

// SandboxNix is the devenv project every trial and its graders run in.
//
//go:embed sandbox.nix
var SandboxNix []byte

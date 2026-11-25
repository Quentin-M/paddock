package sandbox

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

const getTermios, setTermios = syscall.TIOCGETA, syscall.TIOCSETA

// canonical is path as the kernel names it. APFS ignores case, Seatbelt does not: a rule for
// ~/workspace would never match a file under ~/Workspace. A path that does not exist stays as is.
func canonical(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return path
	}
	defer f.Close()
	var buf [1024]byte // MAXPATHLEN
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		return path
	}
	if n := bytes.IndexByte(buf[:], 0); n > 0 {
		return string(buf[:n])
	}
	return path
}

// scratchRoot is this user's private directory outside the home directory; the uid is appended.
const scratchRoot = "/private/tmp/sbx-"

// tools maps a pinned tool to its nixpkgs attribute and its binary in the build output.
var tools = map[string][2]string{
	"devenv": {"devenv", "bin/devenv"},
	"nono":   {"nono", "bin/nono"},
	"bash":   {"bashInteractive", "bin/bash"}, // devenv's env script needs a current bash
}

// basePath is what a sandboxed session starts from, before devenv's PATH.
func (s *Sandbox) basePath() (string, error) { return "/usr/bin:/bin:/usr/sbin:/sbin", nil }

// Namespaces is Linux's question; Seatbelt needs no setup.
func Namespaces() error { return nil }

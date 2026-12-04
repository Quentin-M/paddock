package sandbox

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const getTermios, setTermios = syscall.TIOCGETA, syscall.TIOCSETA

// userTemp is this user's temp directory, /var/folders/…/T/, as confstr(_CS_DARWIN_USER_TEMP_DIR) names it.
var userTemp = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	dir := strings.TrimSpace(string(out))
	if err != nil || !strings.HasPrefix(dir, "/") || !strings.HasSuffix(dir, "/") {
		return "", fmt.Errorf("sandbox: getconf DARWIN_USER_TEMP_DIR gave %q: %v", dir, err)
	}
	return dir, nil
})

// sessionTmp is a sandboxed session's TMPDIR. In a sandboxed process, the first lookup of the
// user temp dir (sqlite's init makes one) resets TMPDIR to that dir, which the sandbox cannot
// write. DIRHELPER_USER_DIR_SUFFIX makes the lookup return T/<name>/ instead: this directory, so
// TMPDIR keeps its value. The string matches confstr's byte for byte, or libSystem rewrites it.
func sessionTmp(dir, name string) (string, [][2]string, error) {
	base, err := userTemp()
	if err != nil {
		return "", nil, err
	}
	tmp := base + name + "/"
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return "", nil, fmt.Errorf("sandbox: session TMPDIR: %w", err)
	}
	return tmp, [][2]string{{"DIRHELPER_USER_DIR_SUFFIX", name}}, nil
}

func dropSessionTmp(name string) {
	if base, err := userTemp(); err == nil && strings.HasPrefix(name, "sbx-") && !strings.Contains(name, "/") {
		os.RemoveAll(base + name)
	}
}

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

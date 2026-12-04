package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const getTermios, setTermios = syscall.TCGETS, syscall.TCSETS

func canonical(path string) string { return path }

// sessionTmp is a sandboxed session's TMPDIR: its own directory's tmp.
func sessionTmp(dir, name string) (string, [][2]string, error) { return dir + "/tmp", nil, nil }

func dropSessionTmp(name string) {}

// scratchRoot is this user's private directory outside the home directory; the uid is appended.
const scratchRoot = "/tmp/sbx-"

// tools maps a pinned tool to its nixpkgs attribute and its binary in the build output.
var tools = map[string][2]string{
	"devenv":    {"devenv", "bin/devenv"},
	"bwrap":     {"bubblewrap", "bin/bwrap"},
	"bash":      {"bashInteractive", "bin/bash"}, // devenv's env script needs a current bash
	"coreutils": {"coreutils", "bin/mkfifo"},     // NixOS has no /usr/bin
}

// basePath is what a sandboxed session starts from, before devenv's PATH: the OS's, then the
// pinned coreutils for a distribution without them.
func (s *Sandbox) basePath() (string, error) {
	mkfifo, err := s.tool("coreutils")
	if err != nil {
		return "", err
	}
	return "/usr/bin:/bin:/usr/sbin:/sbin:" + filepath.Dir(mkfifo), nil
}

// Namespaces reports why bubblewrap cannot make a sandbox here, nil when it can.
func Namespaces() error {
	read := func(path string) string { b, _ := os.ReadFile(path); return strings.TrimSpace(string(b)) }
	switch {
	case read("/proc/sys/user/max_user_namespaces") == "0":
		return errors.New("user namespaces are off: sysctl user.max_user_namespaces=0")
	case read("/proc/sys/kernel/unprivileged_userns_clone") == "0":
		return errors.New("unprivileged user namespaces are off: sysctl kernel.unprivileged_userns_clone=0")
	case read("/proc/sys/kernel/apparmor_restrict_unprivileged_userns") == "1" && os.Getenv("SBX_BWRAP") == "":
		return errors.New("AppArmor restricts unprivileged user namespaces: give the pinned bwrap a profile " +
			"(see /etc/apparmor.d/bwrap-userns-restrict), or point SBX_BWRAP at /usr/bin/bwrap")
	}
	return nil
}

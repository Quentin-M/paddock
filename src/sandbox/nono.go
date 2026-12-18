package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// profile is the nono profile, macOS Seatbelt: default-deny, then exactly the policy and the
// grants. It also returns the XDG symlinks the session dir needs.
func profile(l layout, p *Policy, g Grants) (profile []byte, links [][2]string, err error) {
	a, err := resolve(l, p, g)
	if err != nil {
		return nil, nil, err
	}
	writeDirs := a.writeDirs
	// gh keeps its token in the login Keychain, so isolation.github opens it too.
	keychain := p.Isolation.Keychain || p.Isolation.Github
	if keychain {
		writeDirs = append(slices.Clip(writeDirs), l.home+"/Library/Keychains")
	}
	// op keeps its account list and device id here; it refuses a config dir others can read.
	if p.Isolation.OnePassword {
		op := l.home + "/.config/op"
		if err := os.MkdirAll(op, 0o700); err != nil {
			return nil, nil, err
		}
		writeDirs = append(slices.Clip(writeDirs), op)
	}
	// sbx.invalid keeps nono's proxy on when no host is allowed; without an allowlist nono leaves
	// the network open.
	domains := []any{"sbx.invalid"}
	for _, h := range a.hosts {
		if a.whole[h] {
			domains = append(domains, h)
		} else {
			domains = append(domains, map[string]any{"domain": h, "endpoints": a.paths[h]})
		}
	}

	lit := func(kind string, paths ...string) string {
		out := make([]string, len(paths))
		for i, path := range paths {
			out[i] = "(" + kind + ` "` + path + `")`
		}
		return strings.Join(out, " ")
	}
	pr := l.project
	// coreutils `ln -snf` goes through a CuXXXXXX temporary name next to its target.
	lnTemp := regexp.MustCompile(`[^A-Za-z0-9/_-]`).ReplaceAllString(pr, `\$0`) + `/\.devenv/Cu[A-Za-z0-9]+$`
	rules := []string{
		"(deny file-write* " + lit("literal", a.guardFiles...) + " " + lit("subpath", a.guardDirs...) + ")",
		"(allow file-write* " + lit("subpath", pr+"/.devenv/state") + " " + lit("literal", pr+"/.devenv/run") + ` (regex #"^` + lnTemp + `"))`,
		"(deny file-read* file-write* " + lit("literal", l.zdot+"/.zsh_history") + ")",
	}
	if len(a.protectDirs)+len(a.protectFiles) > 0 {
		rules = append(rules, "(deny file-write* "+strings.TrimSpace(lit("literal", a.protectFiles...)+" "+lit("subpath", a.protectDirs...))+")")
	}
	if len(a.listed) > 0 {
		rules = append(rules, "(allow file-read-data "+lit("literal", a.listed...)+")")
	}
	if len(a.symlinks) > 0 {
		rules = append(rules, "(allow file-read-metadata file-read-data "+lit("literal", a.symlinks...)+")")
	}
	// An agent checks a peer's socket with lstat before it replies, by the name the peer
	// published: /tmp/cc-socks/1.sock goes through the /tmp symlink, which nono never grants.
	var names, dirs []string
	for _, d := range l.sockets {
		dirs = append(dirs, canonical(d))
		for q := d; q != "/"; q = filepath.Dir(q) {
			names = append(names, q)
		}
	}
	if len(dirs) > 0 {
		rules = append(rules, "(allow file-read-metadata "+lit("literal", names...)+" "+lit("subpath", dirs...)+")")
	}
	if keychain {
		rules = append(rules, `(allow mach-lookup (global-name "com.apple.SecurityServer") (global-name "com.apple.securityd.xpc") (global-name "com.apple.security.agent") (global-name "com.apple.security.authhost"))`)
	}
	// op asks the 1Password app through its helper, and the app prompts before it hands over an
	// item. The vault files stay denied.
	if p.Isolation.OnePassword {
		rules = append(rules, `(allow mach-lookup (global-name "2BUA8C4S2C.com.1password.browser-helper"))`)
	}
	// Attaching to shared memory and using semaphores, which Postgres needs. macOS lets any
	// sandbox create a segment (the kernel does not ask), so without this switch a program that
	// tries leaves one behind that it can neither use nor remove.
	if p.Isolation.Ipc {
		rules = append(rules, "(allow ipc-sysv-shm)", "(allow ipc-sysv-sem)", "(allow ipc-posix-shm*)", "(allow ipc-posix-sem*)")
	}
	if !p.Isolation.Clipboard {
		rules = append(rules, `(deny mach-lookup (global-name "com.apple.pasteboard.1"))`)
	}
	// A browser login (aws sso login) waits for its callback on a random loopback port.
	if a.loopback {
		rules = append(rules, `(allow network-bind (local ip "localhost:*"))`, `(allow network-inbound (local ip "localhost:*"))`)
	}
	// The policy's denies again as raw rules, last: nono lifts its own under a granted parent.
	if len(a.denied) > 0 {
		rules = append(rules, "(deny file-read-data file-write* "+lit("subpath", a.denied...)+")")
	}

	origins, localhost := []string{}, false
	for _, o := range slices.Concat(p.Network.Browser, a.origins) {
		if o == "http://localhost" {
			localhost = true
		} else {
			origins = append(origins, o)
		}
	}
	profile, err = json.Marshal(map[string]any{
		"meta":     map[string]any{"name": "sbx"},
		"groups":   map[string]any{"exclude": []string{"system_read_macos", "system_write_macos"}},
		"security": map[string]any{"signal_mode": "allow_same_sandbox", "process_info_mode": "allow_same_sandbox"},
		"workdir":  map[string]any{"access": "readwrite"},
		"filesystem": map[string]any{
			"read": append([]string{"/bin", "/sbin", "/usr", "/System", "/Library", "/dev", "/etc", "/private/var/select",
				"/private/var/db/timezone", "/nix"}, a.readDirs...),
			"read_file":         a.readFiles,
			"allow":             append([]string{l.dir, l.tmp, l.runtime}, writeDirs...),
			"allow_file":        append([]string{"/dev/null", "/dev/tty"}, a.writeFiles...),
			"deny":              append([]string{}, a.denied...),
			"bypass_protection": slices.Concat(a.readDirs, a.readFiles, writeDirs, a.writeFiles),
		},
		"network": map[string]any{
			"allow_domain": domains,
			"open_port":    append([]int{}, p.Network.Ports.Host...),
			"listen_port":  append([]int{}, p.Network.Ports.Sandbox...),
		},
		"open_urls":                   map[string]any{"allow_origins": origins, "allow_localhost": localhost},
		"env_credentials":             a.secrets,
		"environment":                 map[string]any{"allow_vars": append(slices.Clip(a.env), "NONO_*")},
		"unsafe_macos_seatbelt_rules": rules,
	})
	return profile, a.links, err
}

package sandbox

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// share is what one isolation switch shares with the laptop, read off this machine's config at
// launch: a cluster or SSO profile added outside works in the next session, project untouched.
type share struct {
	read, write    []string // host paths; a missing one is skipped
	hosts, origins []string // hosts reachable whole ("*." for subdomains), origins the browser may open
	env            []string // host variables passed in
	loopback       bool     // serve any loopback port: a browser login's callback lands on a random one
}

var (
	hostPattern = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	awsRegion   = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
)

// shares lists what each isolation switch the policy turns on shares.
func shares(p *Policy, home string) []share {
	var out []share
	if p.Isolation.Ssh {
		out = append(out, sshShare(home))
	}
	if p.Isolation.Github {
		// gh's hosts.yml names the account; the token sits in the login Keychain (nono.go).
		out = append(out, share{read: []string{home + "/.config/gh"}, hosts: githubHosts,
			env: []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_HOST"}})
	}
	if p.Isolation.Aws {
		out = append(out, awsShare(home))
	}
	if p.Isolation.Kube {
		out = append(out, kubeShare(home))
	}
	return out
}

// sshShare is the agent, ssh's config and known hosts, and what git signs with: the key and the
// allowed signers its config names. A symlinked key is granted where it points.
func sshShare(home string) share {
	s := share{read: []string{home + "/.ssh/config", home + "/.ssh/known_hosts"}, env: []string{"SSH_AUTH_SOCK", "GIT_SSH"}}
	for _, key := range []string{"user.signingKey", "gpg.ssh.allowedSignersFile"} {
		out, err := exec.Command("git", "-C", "/", "config", "--get", key).Output()
		v := strings.TrimSpace(string(out))
		if err != nil || v == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(v, "~/"); ok {
			v = filepath.Join(home, rest)
		}
		// A literal key ("key::ssh-ed25519 ...") is no file.
		if filepath.IsAbs(v) {
			s.read = append(s.read, filepath.Clean(v))
		}
	}
	return s
}

// awsShare is ~/.aws read-only, its SSO and CLI token caches writable, AWS's hosts, and the SSO
// login: the browser opens the portal and the OIDC pages of each sso_region in ~/.aws/config,
// then calls back on a loopback port. A credential_process in the config runs on the host too,
// so the sandbox never rewrites it.
func awsShare(home string) share {
	dir := home + "/.aws"
	s := share{read: []string{dir}, hosts: []string{"*.amazonaws.com", "*.awsapps.com"},
		env: []string{"AWS_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION"}, loopback: true}
	if exists(dir) {
		for _, c := range []string{"sso", "cli"} {
			if err := os.MkdirAll(filepath.Join(dir, c, "cache"), 0o700); err != nil {
				fmt.Fprintf(os.Stderr, "sbx: isolation.aws: %v\n", err)
				continue
			}
			s.write = append(s.write, filepath.Join(dir, c))
		}
	}
	f, err := os.Open(dir + "/config")
	if err != nil {
		return s
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch {
		case !ok:
		case k == "sso_region" && awsRegion.MatchString(v):
			s.origins = append(s.origins, "https://oidc."+v+".amazonaws.com", "https://device.sso."+v+".amazonaws.com")
		case k == "sso_start_url":
			if u, err := url.Parse(v); err == nil && u.Scheme == "https" && u.Hostname() != "" {
				s.origins = append(s.origins, "https://"+strings.ToLower(u.Hostname()))
			}
		}
	}
	slices.Sort(s.origins)
	s.origins = slices.Compact(s.origins)
	return s
}

// kubeShare is ~/.kube and the files $KUBECONFIG names, read-only (an exec plugin there runs on
// the host too), kubectl's cache writable, the API server of every cluster they list, and the
// OIDC issuer kubelogin signs in at.
func kubeShare(home string) share {
	dir := home + "/.kube"
	var files []string
	for _, f := range filepath.SplitList(os.Getenv("KUBECONFIG")) {
		if filepath.IsAbs(f) {
			files = append(files, filepath.Clean(f))
		}
	}
	if len(files) == 0 {
		files = []string{dir + "/config"}
	}
	s := share{read: append([]string{dir}, files...), env: []string{"KUBECONFIG"}}
	if exists(dir) {
		if err := os.MkdirAll(dir+"/cache", 0o700); err != nil {
			fmt.Fprintf(os.Stderr, "sbx: isolation.kube: %v\n", err)
		} else {
			s.write = []string{dir + "/cache"}
		}
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var c struct {
			Clusters []struct {
				Cluster struct{ Server string }
			}
			Users []struct {
				User struct {
					Exec struct{ Args []string }
				}
			}
		}
		if err := yaml.Unmarshal(b, &c); err != nil {
			fmt.Fprintf(os.Stderr, "sbx: isolation.kube: %s: %v\n", file, err)
			continue
		}
		for _, cl := range c.Clusters {
			if u, err := url.Parse(cl.Cluster.Server); err == nil {
				if h := strings.ToLower(u.Hostname()); hostName.MatchString(h) {
					s.hosts = append(s.hosts, h)
				}
			}
		}
		// kubelogin (kubectl oidc-login) signs in at its issuer in the browser and gets the code
		// back on a loopback port.
		for _, user := range c.Users {
			for _, arg := range user.User.Exec.Args {
				issuer, ok := strings.CutPrefix(arg, "--oidc-issuer-url=")
				u, err := url.Parse(issuer)
				if !ok || err != nil || u.Scheme != "https" || !hostName.MatchString(strings.ToLower(u.Hostname())) {
					continue
				}
				h := strings.ToLower(u.Hostname())
				s.hosts, s.origins, s.loopback = append(s.hosts, h), append(s.origins, "https://"+h), true
			}
		}
	}
	return s
}

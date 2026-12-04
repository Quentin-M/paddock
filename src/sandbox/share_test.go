package sandbox

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// A home of its own: git reads its config from here, not from the machine running the test.
func shareHome(t *testing.T) (string, layout) {
	home := tmp(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home+"/.config")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("KUBECONFIG", "")
	return home, layout{home: home, project: tmp(t), self: "/bin/paddock", dir: home + "/session"}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	must(t, os.MkdirAll(path[:strings.LastIndex(path, "/")], 0o700))
	must(t, os.WriteFile(path, []byte(body), 0o600))
}

func fsList(m map[string]any, key string) []string {
	return strs(m["filesystem"].(map[string]any)[key])
}

// isolation.ssh opens the key git signs with, where its symlink points, and the allowed signers;
// no other key beside them.
func TestSshShareGrantsTheSigningKey(t *testing.T) {
	home, l := shareHome(t)
	write(t, home+"/.ssh/id_rsa", "k")
	write(t, home+"/.ssh/id_other", "k")
	write(t, home+"/.ssh/allowed_signers", "s")
	must(t, os.Symlink(home+"/.ssh/id_rsa", home+"/.ssh/git_signing_key"))
	write(t, home+"/.gitconfig", "[user]\n\tsigningKey = ~/.ssh/git_signing_key\n[gpg \"ssh\"]\n\tallowedSignersFile = ~/.ssh/allowed_signers\n")
	for _, on := range []bool{false, true} {
		p := &Policy{}
		p.Isolation.Ssh = on
		m, _ := profileOf(t, l, p, Grants{})
		files := fsList(m, "read_file")
		if got := slices.Contains(files, home+"/.ssh/id_rsa") && slices.Contains(files, home+"/.ssh/allowed_signers"); got != on {
			t.Errorf("ssh=%v: read_file %v", on, files)
		}
		if slices.Contains(files, home+"/.ssh/id_other") {
			t.Errorf("ssh=%v opened another key: %v", on, files)
		}
	}
}

// isolation.aws: the config read-only, the token caches writable, AWS's hosts, and the SSO
// login's origins and loopback callback, all from ~/.aws/config.
func TestAwsShareOpensSsoFromTheConfig(t *testing.T) {
	home, l := shareHome(t)
	write(t, home+"/.aws/config", "[sso-session corp]\nsso_region = eu-west-1\nsso_start_url = https://Corp.awsapps.com/start\n"+
		"[profile x]\nsso_session = corp\nregion = us-east-1\nsso_region=bogus region\n")
	for _, on := range []bool{false, true} {
		p := &Policy{}
		p.Isolation.Aws = on
		m, _ := profileOf(t, l, p, Grants{})
		domains, _ := json.Marshal(m["network"].(map[string]any)["allow_domain"])
		origins := strs(m["open_urls"].(map[string]any)["allow_origins"])
		rules := strings.Join(strs(m["unsafe_macos_seatbelt_rules"]), "\n")
		got := map[string]bool{
			"config read": slices.Contains(fsList(m, "read"), home+"/.aws"),
			"sso cache":   slices.Contains(fsList(m, "allow"), home+"/.aws/sso"),
			"cli cache":   slices.Contains(fsList(m, "allow"), home+"/.aws/cli"),
			"aws hosts":   strings.Contains(string(domains), `"*.amazonaws.com"`) && strings.Contains(string(domains), `"*.awsapps.com"`),
			"portal":      slices.Contains(origins, "https://corp.awsapps.com"),
			"oidc":        slices.Contains(origins, "https://oidc.eu-west-1.amazonaws.com"),
			"callback":    strings.Contains(rules, `(allow network-bind (local ip "localhost:*"))`),
		}
		if slices.Contains(fsList(m, "allow"), home+"/.aws") {
			t.Errorf("aws=%v: ~/.aws is writable", on)
		}
		for what, ok := range got {
			if ok != on {
				t.Errorf("aws=%v: %s is %v (origins %v, domains %s)", on, what, ok, origins, domains)
			}
		}
		if slices.ContainsFunc(origins, func(o string) bool { return strings.Contains(o, "bogus") }) {
			t.Errorf("a malformed sso_region became an origin: %v", origins)
		}
	}
}

// isolation.kube: every cluster server in the kubeconfig and kubelogin's issuer; the config
// read-only, kubectl's cache writable.
func TestKubeShareOpensEachClusterServer(t *testing.T) {
	home, l := shareHome(t)
	write(t, home+"/.kube/config", "clusters:\n- name: a\n  cluster:\n    server: https://ABC.gr7.eu-west-1.eks.amazonaws.com\n"+
		"- name: b\n  cluster:\n    server: https://k8s.example.net:6443\n"+
		"users:\n- name: u\n  user:\n    exec:\n      command: kubectl\n      args: [oidc-login, get-token, --oidc-issuer-url=https://SSO.example.org/realms/x]\n")
	p := &Policy{}
	p.Isolation.Kube = true
	m, _ := profileOf(t, l, p, Grants{})
	domains, _ := json.Marshal(m["network"].(map[string]any)["allow_domain"])
	for _, want := range []string{`"abc.gr7.eu-west-1.eks.amazonaws.com"`, `"k8s.example.net"`, `"sso.example.org"`} {
		if !strings.Contains(string(domains), want) {
			t.Errorf("allow_domain %s lacks %s", domains, want)
		}
	}
	if !slices.Contains(fsList(m, "read"), home+"/.kube") || !slices.Contains(fsList(m, "allow"), home+"/.kube/cache") ||
		slices.Contains(fsList(m, "allow"), home+"/.kube") {
		t.Errorf("read %v, allow %v", fsList(m, "read"), fsList(m, "allow"))
	}
	origins := strs(m["open_urls"].(map[string]any)["allow_origins"])
	rules := strings.Join(strs(m["unsafe_macos_seatbelt_rules"]), "\n")
	if !slices.Contains(origins, "https://sso.example.org") || !strings.Contains(rules, `network-bind`) {
		t.Errorf("kubelogin's issuer: origins %v, loopback %v", origins, strings.Contains(rules, `network-bind`))
	}
	vars := strs(m["environment"].(map[string]any)["allow_vars"])
	if !slices.Contains(vars, "KUBECONFIG") {
		t.Errorf("allow_vars %v lacks KUBECONFIG", vars)
	}
}

// "*.example.com" in network.allow covers names under example.com on Linux's gate, not the
// apex, and a host listed whole covers itself only.
func TestGateMatchesWildcardHosts(t *testing.T) {
	if _, err := parsePolicy([]byte(`{"Network": {"Allow": ["*.amazonaws.com"]}}`)); err != nil {
		t.Fatal(err)
	}
	g := newGate(&access{whole: map[string]bool{"*.amazonaws.com": true, "example.com": true}})
	for host, ok := range map[string]bool{"sts.amazonaws.com": true, "a.b.amazonaws.com": true, "amazonaws.com": false,
		"evilamazonaws.com": false, "example.com": true, "sub.example.com": false} {
		if err := g.check(host); (err == nil) != ok {
			t.Errorf("check(%s) = %v, want ok=%v", host, err, ok)
		}
	}
}

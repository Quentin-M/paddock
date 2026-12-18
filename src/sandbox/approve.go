package sandbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// An approval holds while every file the evaluation read is byte-identical, and while the
// evaluator itself (devenv, the embedded module, the nixpkgs switches) is the same.
type approval struct {
	Context string  `json:"context"`
	Policy  string  `json:"policy"` // "" when the project does not enable the sandbox
	Inputs  []input `json:"inputs"`
}

type input struct {
	Path string `json:"path"`
	Sum  string `json:"sum"`
	// Kept for nix and yaml sources only, to show a diff before the next approval.
	Text string `json:"text,omitempty"`
}

// Env is an approved project: devenv's environment script, and its policy when sandboxed.
type Env struct {
	script string
	policy *Policy // nil: the project does not set sandbox.enable
	path   string  // the policy file in the nix store
}

// Sandboxed is whether the project runs inside a sandbox, on an OS that can enforce one.
func (e *Env) Sandboxed() bool { return e.policy != nil && Supported }

// Policy is the project's sandbox policy; nil when it has none.
func (e *Env) Policy() *Policy { return e.policy }

var (
	inputLine  = regexp.MustCompile(`(?m)^\s*#\s*input\s+(\S+):\s*(\S+)\s*$`)
	inputName  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
	inputURL   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:[^\s"'\\]+$`)
	policyPath = regexp.MustCompile(`^/nix/store/[a-z0-9]{32}-sbx-policy\.json$`)
	storePath  = regexp.MustCompile(`^/nix/store/[a-z0-9]{32}-[A-Za-z0-9._+-]+(/[A-Za-z0-9._+/-]+)?$`)
)

// What devenv's env script ends with. The session runs shellHook itself, after the tasks.
const shellHookEval = "\neval \"${shellHook:-}\"\n"

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func reviewable(path string) bool {
	return strings.HasSuffix(path, ".nix") || strings.HasSuffix(path, ".yaml")
}

// Prepare returns p's approved environment. A new or changed project is shown as a diff and
// approved with one key; without a terminal it is refused.
func (s *Sandbox) Prepare(p Project) (*Env, error) {
	rec, env, ok, missing := s.checkDirect(p)
	if ok {
		return env, nil
	}
	if missing && s.worktreeApproved(p) {
		return s.approve(p, nil)
	}
	if !isTerminal(os.Stdin) || !isTerminal(os.Stderr) {
		return nil, fmt.Errorf("sandbox: %s is new or changed since its approval; trust it with: paddock approve", p.Dir)
	}
	s.review(p, rec)
	if !confirm("sbx: evaluate it and enter? [y/N] ") {
		return nil, ErrDeclined
	}
	return s.approve(p, nil)
}

// ErrDeclined is a "no" at the approval prompt.
var ErrDeclined = errors.New("sandbox: not approved")

// Approve evaluates p on the host and trusts that exact state, printing the policy (or its diff
// against the last approval) to out.
func (s *Sandbox) Approve(p Project, out io.Writer) error {
	_, err := s.approve(p, out)
	return err
}

func (s *Sandbox) context() (string, error) {
	devenv, err := s.tool("devenv")
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(devenv); err == nil {
		devenv = resolved
	}
	return strings.Join([]string{devenv, s.root, sum([]byte(moduleNix)),
		os.Getenv("NIXPKGS_ALLOW_INSECURE"), os.Getenv("NIXPKGS_ALLOW_BROKEN")}, ":"), nil
}

func (s *Sandbox) snapshot(p Project) (*approval, error) {
	ctx, err := s.context()
	if err != nil {
		return nil, err
	}
	a := &approval{Context: ctx}
	list, err := os.ReadFile(p.Dir + "/.devenv/input-paths.txt")
	if err != nil {
		return nil, err
	}
	scratch, err := s.scratch()
	if err != nil {
		return nil, err
	}
	for _, path := range strings.Split(string(list), "\n") {
		// devenv lists its own runtime state as an input; it is not source.
		if path == "" || strings.HasPrefix(path, scratch+"/run/") {
			continue
		}
		a.Inputs = append(a.Inputs, snap(path))
	}
	return a, nil
}

func snap(path string) input {
	in := input{Path: path}
	st, err := os.Stat(path)
	switch {
	case err != nil:
		in.Sum = "absent"
	case st.IsDir():
		h := sha256.New()
		entries, _ := os.ReadDir(path)
		for _, e := range entries {
			if info, err := e.Info(); err == nil {
				fmt.Fprintf(h, "%s %d %d\n", e.Name(), info.Size(), info.ModTime().UnixNano())
			}
		}
		in.Sum = "dir:" + hex.EncodeToString(h.Sum(nil))
	default:
		b, err := os.ReadFile(path)
		if err != nil {
			in.Sum = "unreadable"
			break
		}
		in.Sum = sum(b)
		if reviewable(path) && len(b) <= 1<<18 {
			in.Text = string(b)
		}
	}
	return in
}

func (a *approval) holds(now *approval) bool {
	if a.Context != now.Context || len(a.Inputs) != len(now.Inputs) {
		return false
	}
	for i, in := range a.Inputs {
		if in.Path != now.Inputs[i].Path || in.Sum != now.Inputs[i].Sum {
			return false
		}
	}
	return true
}

func (s *Sandbox) record(p Project, ext string) string {
	return filepath.Join(s.root, "approved", strings.ReplaceAll(p.Dir, "/", "%")+ext)
}

// check returns the last approval (nil for a new project), and the environment when it holds.
func (s *Sandbox) check(p Project) (*approval, *Env, bool) {
	rec, env, ok, _ := s.checkDirect(p)
	return rec, env, ok
}

func (s *Sandbox) checkDirect(p Project) (*approval, *Env, bool, bool) {
	b, err := os.ReadFile(s.record(p, ".json"))
	if err != nil {
		return nil, nil, false, errors.Is(err, os.ErrNotExist)
	}
	rec := new(approval)
	if json.Unmarshal(b, rec) != nil {
		return nil, nil, false, false
	}
	now, err := s.snapshot(p)
	if err != nil || !rec.holds(now) {
		return rec, nil, false, false
	}
	script, err := os.ReadFile(s.record(p, ".sh"))
	if err != nil {
		return rec, nil, false, false
	}
	env, err := loadEnv(rec.Policy, string(script))
	if err != nil {
		return rec, nil, false, false
	}
	return rec, env, true, false
}

type worktree struct {
	childDir, childRepo   string
	parentDir, parentRepo string
}

var implicitDevenvFiles = []string{
	"devenv.nix",
	"devenv.yaml",
	"devenv.lock",
	"devenv.local.nix",
	"devenv.local.yaml",
	".env",
	".envrc",
	"secretspec.toml",
}

func (s *Sandbox) worktreeApproved(p Project) bool {
	wt, ok := worktreeOrigin(p.Dir)
	if !ok {
		return false
	}
	parentProj := Project{Dir: wt.parentDir, Start: wt.parentDir}
	parentRec, _, parentOK, _ := s.checkDirect(parentProj)
	if !parentOK || parentRec == nil || len(parentRec.Inputs) == 0 {
		return false
	}
	if parentRec.Policy != "" && !policyPath.MatchString(parentRec.Policy) {
		return false
	}
	ctx, err := s.context()
	if err != nil || parentRec.Context != ctx {
		return false
	}
	covered := make(map[string]bool, len(parentRec.Inputs))
	remapped := make([]input, 0, len(parentRec.Inputs))
	for _, in := range parentRec.Inputs {
		if in.Path == "" || !filepath.IsAbs(in.Path) || in.Sum == "" || in.Sum == "unreadable" {
			return false
		}
		cleanIn := filepath.Clean(in.Path)
		repoRel, inParent := relUnder(wt.parentRepo, cleanIn)
		if !inParent {
			if !strings.HasPrefix(cleanIn, "/nix/store/") || snap(in.Path).Sum != in.Sum {
				return false
			}
			remapped = append(remapped, input{Path: in.Path, Sum: in.Sum})
			continue
		}
		if repoRel == "." {
			return false
		}
		childPath := filepath.Join(wt.childRepo, repoRel)
		projRel, inProj := relUnder(wt.childDir, childPath)
		if inProj {
			covered[filepath.ToSlash(projRel)] = true
		}
		switch {
		case in.Sum == "absent":
			if !containedAbsent(wt.childRepo, repoRel) {
				return false
			}
		case strings.HasPrefix(in.Sum, "dir:"):
			if !containedDir(wt.childRepo, repoRel) || !sameDirContents(cleanIn, childPath, wt.childRepo) {
				return false
			}
		default:
			if inProj && isGeneratedInput(projRel) && containedAbsent(wt.childRepo, repoRel) {
				remapped = append(remapped, input{Path: childPath, Sum: in.Sum})
				continue
			}
			if !containedRegularFile(wt.childRepo, repoRel) || snap(childPath).Sum != in.Sum {
				return false
			}
		}
		remapped = append(remapped, input{Path: childPath, Sum: in.Sum})
	}
	for _, name := range implicitDevenvFiles {
		if !covered[name] && !containedAbsent(wt.childDir, name) {
			return false
		}
	}
	return s.checkChildInputPaths(wt, parentRec.Context, remapped)
}

func (s *Sandbox) checkChildInputPaths(wt worktree, wantCtx string, remapped []input) bool {
	if _, err := os.Lstat(filepath.Join(wt.childDir, ".devenv")); err == nil {
		if !containedDir(wt.childDir, ".devenv") {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	listRel := filepath.Join(".devenv", "input-paths.txt")
	if _, err := os.Lstat(filepath.Join(wt.childDir, listRel)); err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	if !containedRegularFile(wt.childDir, listRel) {
		return false
	}
	childNow, err := s.snapshot(Project{Dir: wt.childDir, Start: wt.childDir})
	if err != nil || childNow.Context != wantCtx || len(childNow.Inputs) != len(remapped) {
		return false
	}
	for i, got := range childNow.Inputs {
		want := remapped[i]
		if filepath.Clean(got.Path) != filepath.Clean(want.Path) || got.Sum != want.Sum {
			return false
		}
		if repoRel, inChild := relUnder(wt.childRepo, filepath.Clean(got.Path)); inChild {
			switch {
			case got.Sum == "absent":
				if !containedAbsent(wt.childRepo, repoRel) {
					return false
				}
			case strings.HasPrefix(got.Sum, "dir:"):
				if !containedDir(wt.childRepo, repoRel) {
					return false
				}
			default:
				if !containedRegularFile(wt.childRepo, repoRel) {
					return false
				}
			}
		}
	}
	return true
}

func worktreeOrigin(dir string) (worktree, bool) {
	if dir == "" {
		return worktree{}, false
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return worktree{}, false
	}
	childDir := canonical(realDir)
	wtRoot := ""
	for d := childDir; ; d = filepath.Dir(d) {
		info, err := os.Lstat(filepath.Join(d, ".git"))
		if err == nil {
			if !info.Mode().IsRegular() {
				return worktree{}, false
			}
			wtRoot = d
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(d) == d {
			return worktree{}, false
		}
	}
	subRel, ok := relUnder(wtRoot, childDir)
	if !ok {
		return worktree{}, false
	}
	gitLine, ok := readBoundedLine(filepath.Join(wtRoot, ".git"))
	if !ok {
		return worktree{}, false
	}
	ref, ok := strings.CutPrefix(gitLine, "gitdir:")
	if !ok {
		return worktree{}, false
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return worktree{}, false
	}
	if !filepath.IsAbs(ref) {
		ref = filepath.Join(wtRoot, ref)
	}
	wtGitDir, err := filepath.EvalSymlinks(filepath.Clean(ref))
	if err != nil {
		return worktree{}, false
	}
	wtGitDir = canonical(wtGitDir)
	st, err := os.Stat(wtGitDir)
	if err != nil || !st.IsDir() {
		return worktree{}, false
	}
	worktreesDir := filepath.Dir(wtGitDir)
	parentGitDir := filepath.Dir(worktreesDir)
	if filepath.Base(worktreesDir) != "worktrees" || filepath.Base(parentGitDir) != ".git" {
		return worktree{}, false
	}
	commonLine, ok := readBoundedLine(filepath.Join(wtGitDir, "commondir"))
	if !ok || commonLine == "" {
		return worktree{}, false
	}
	commonPath := commonLine
	if !filepath.IsAbs(commonPath) {
		commonPath = filepath.Join(wtGitDir, commonPath)
	}
	commonReal, err := filepath.EvalSymlinks(filepath.Clean(commonPath))
	if err != nil || canonical(commonReal) != parentGitDir {
		return worktree{}, false
	}
	backLine, ok := readBoundedLine(filepath.Join(wtGitDir, "gitdir"))
	if !ok || backLine == "" {
		return worktree{}, false
	}
	backPath := backLine
	if !filepath.IsAbs(backPath) {
		backPath = filepath.Join(wtGitDir, backPath)
	}
	backReal, err := filepath.EvalSymlinks(filepath.Clean(backPath))
	if err != nil || canonical(backReal) != filepath.Join(wtRoot, ".git") {
		return worktree{}, false
	}
	parentRepoReal, err := filepath.EvalSymlinks(filepath.Dir(parentGitDir))
	if err != nil {
		return worktree{}, false
	}
	parentRepo := canonical(parentRepoReal)
	if parentRepo == wtRoot {
		return worktree{}, false
	}
	parentDirCandidate := parentRepo
	if subRel != "." {
		parentDirCandidate = filepath.Join(parentRepo, subRel)
	}
	parentDirReal, err := filepath.EvalSymlinks(parentDirCandidate)
	if err != nil {
		return worktree{}, false
	}
	parentDir := canonical(parentDirReal)
	if !under(parentDir, parentRepo) || parentDir == childDir {
		return worktree{}, false
	}
	return worktree{
		childDir:   childDir,
		childRepo:  wtRoot,
		parentDir:  parentDir,
		parentRepo: parentRepo,
	}, true
}

func readBoundedLine(path string) (string, bool) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 {
		return "", false
	}
	b, err := os.ReadFile(path)
	if err != nil || bytes.IndexByte(b, 0) >= 0 {
		return "", false
	}
	s := strings.TrimRight(string(b), "\r\n")
	if strings.ContainsAny(s, "\r\n") {
		return "", false
	}
	return strings.TrimSpace(s), true
}

func relUnder(root, path string) (string, bool) {
	root, path = filepath.Clean(root), filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func isGeneratedInput(projRel string) bool {
	s := filepath.ToSlash(filepath.Clean(projRel))
	return s == modulePath || s == "devenv.local.yaml" || strings.HasPrefix(s, ".devenv/bootstrap/")
}

func containedResolve(root, rel string) (string, bool) {
	root = canonical(filepath.Clean(root))
	rel = filepath.Clean(rel)
	if rel == "" || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	if rel == "." {
		return root, true
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		realCur, err := filepath.EvalSymlinks(cur)
		if err != nil {
			return "", false
		}
		realCur = canonical(realCur)
		if !under(realCur, root) {
			return "", false
		}
		cur = realCur
	}
	return cur, true
}

func containedRegularFile(root, rel string) bool {
	resolved, ok := containedResolve(root, rel)
	if !ok {
		return false
	}
	st, err := os.Stat(resolved)
	return err == nil && st.Mode().IsRegular()
}

func containedDir(root, rel string) bool {
	resolved, ok := containedResolve(root, rel)
	if !ok {
		return false
	}
	st, err := os.Stat(resolved)
	return err == nil && st.IsDir()
}

func containedAbsent(root, rel string) bool {
	root = canonical(filepath.Clean(root))
	rel = filepath.Clean(rel)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err != nil {
			return false
		}
		if i == len(parts)-1 {
			return false
		}
		realCur, err := filepath.EvalSymlinks(cur)
		if err != nil {
			return false
		}
		realCur = canonical(realCur)
		if !under(realCur, root) {
			return false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			st, err := os.Stat(realCur)
			if err != nil || !st.IsDir() {
				return false
			}
		} else if !info.IsDir() {
			return false
		}
		cur = realCur
	}
	return false
}

func sameDirContents(parentDir, childDir, childRoot string) bool {
	pEntries, err := os.ReadDir(parentDir)
	if err != nil {
		return false
	}
	cEntries, err := os.ReadDir(childDir)
	if err != nil || len(pEntries) != len(cEntries) {
		return false
	}
	for i, pe := range pEntries {
		ce := cEntries[i]
		if pe.Name() != ce.Name() {
			return false
		}
		pPath := filepath.Join(parentDir, pe.Name())
		cPath := filepath.Join(childDir, ce.Name())
		cRel, ok := relUnder(childRoot, cPath)
		if !ok {
			return false
		}
		pst, err := os.Stat(pPath)
		if err != nil {
			return false
		}
		switch {
		case pst.IsDir():
			if !containedDir(childRoot, cRel) || !sameDirContents(pPath, cPath, childRoot) {
				return false
			}
		case pst.Mode().IsRegular():
			if !containedRegularFile(childRoot, cRel) || snap(pPath).Sum != snap(cPath).Sum {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func loadEnv(policy, script string) (*Env, error) {
	e := &Env{script: script, path: policy}
	if policy == "" {
		return e, nil
	}
	var err error
	e.policy, err = loadPolicy(policy)
	return e, err
}

// envVar reads one variable from a `devenv print-dev-env` script.
func envVar(env, name string) string {
	m := regexp.MustCompile(`(?m)^` + name + `='([^']*)'$`).FindStringSubmatch(env)
	if m == nil {
		return ""
	}
	return m[1]
}

// approve is the only place a project's nix code is evaluated, and it runs none of the project's
// commands: print-dev-env builds the environment without tasks or enterShell.
//
// On a terminal (out == nil) it stays quiet: the diff was just shown, so it prints one line while
// devenv works and erases it. The approve command prints the policy and what it skipped.
func (s *Sandbox) approve(p Project, out io.Writer) (*Env, error) {
	devenv, err := s.tool("devenv")
	if err != nil {
		return nil, err
	}
	old, _, _ := s.check(p)
	if err := os.MkdirAll(p.Dir+"/.devenv/state", 0o755); err != nil {
		return nil, err
	}
	// The module comes from this binary, never from the project.
	if err := writeChanged(filepath.Join(p.Dir, modulePath), []byte(moduleNix)); err != nil {
		return nil, err
	}
	// "# input <name>: <url>" lines in devenv.nix name its inputs, nixpkgs included; devenv records each with its content hash in devenv.lock.
	source, err := os.ReadFile(p.Dir + "/devenv.nix")
	if err != nil {
		return nil, err
	}
	if err := writeInputs(p.Dir, source); err != nil {
		return nil, err
	}
	cmd := exec.Command(devenv, "print-dev-env")
	var progress bytes.Buffer
	cmd.Dir, cmd.Stderr = p.Dir, &progress
	if out == nil {
		if isTerminal(os.Stderr) {
			fmt.Fprint(os.Stderr, "sbx: evaluating ...")
			defer fmt.Fprint(os.Stderr, "\r\x1b[K")
		}
	} else {
		cmd.Stderr = os.Stderr
	}
	scratch, err := s.scratch()
	if err != nil {
		return nil, err
	}
	// Every project may use unfree packages: nixpkgs reads this in devenv's impure eval.
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+scratch+"/run", "NIXPKGS_ALLOW_UNFREE=1")
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("sandbox: devenv failed in %s: %w\n%s", p.Dir, err, progress.Bytes())
	}
	script := string(raw)
	if strings.Count(script, shellHookEval) != 1 {
		return nil, errors.New("sandbox: devenv's env script does not run shellHook exactly once; unsupported devenv version")
	}
	script = strings.Replace(script, shellHookEval, "\n", 1)
	policy := envVar(script, "SBX_POLICY")
	if policy != "" && !policyPath.MatchString(policy) {
		return nil, fmt.Errorf("sandbox: SBX_POLICY %q is not a policy in the nix store", policy)
	}
	rec, err := s.snapshot(p)
	if err != nil {
		return nil, fmt.Errorf("sandbox: devenv left no input list in %s/.devenv: %w", p.Dir, err)
	}
	rec.Policy = policy
	env, err := loadEnv(policy, script)
	if err != nil {
		return nil, err
	}
	switch {
	case out == nil:
	case policy == "":
		fmt.Fprintln(out, "sbx: no sandbox.enable: the environment runs on the host")
	case old != nil && old.Policy == policy:
		fmt.Fprintln(out, "sbx: policy unchanged")
	case old != nil && exists(old.Policy):
		showDiff(out, old.Policy, policy, "approved policy", "policy now")
	default:
		b, _ := os.ReadFile(policy)
		fmt.Fprintln(out, strings.TrimRight(string(b), "\n"))
	}
	// shellHook wants this link; inside the sandbox .devenv is read-only.
	if profile := envVar(script, "DEVENV_PROFILE"); storePath.MatchString(profile) {
		link := p.Dir + "/.devenv/profile"
		if target, _ := os.Readlink(link); target != profile {
			os.Remove(link)
			os.Symlink(profile, link)
		}
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(s.record(p, ".sh"), []byte(script), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(s.record(p, ".json"), b, 0o600); err != nil {
		return nil, err
	}
	if out == nil {
		return env, nil
	}
	fmt.Fprintf(os.Stderr, "sbx: approved %s\n", p.Dir)
	if env.policy != nil {
		// A path the policy names that this laptop does not have is skipped.
		var missing []string
		for _, raw := range append(append([]string{}, env.policy.Filesystem.Read...), env.policy.Filesystem.Write...) {
			if path, err := expand(raw, s.home, p.Dir); err == nil && !exists(path) {
				missing = append(missing, raw)
			}
		}
		if len(missing) > 0 {
			fmt.Fprintf(os.Stderr, "sbx: not on this laptop, skipped: %s\n", strings.Join(missing, " "))
		}
	}
	return env, nil
}

// showDiff prints a unified diff of two files, coloured when it goes to a terminal.
func showDiff(w io.Writer, from, to, fromLabel, toLabel string) {
	diff, _ := exec.Command("/usr/bin/diff", "-u", "-L", fromLabel, "-L", toLabel, from, to).Output()
	f, terminal := w.(*os.File)
	w.Write(paint(diff, terminal && isTerminal(f) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"))
}

func paint(diff []byte, colour bool) []byte {
	if !colour {
		return diff
	}
	var out bytes.Buffer
	for _, line := range bytes.SplitAfter(diff, []byte("\n")) {
		code := ""
		switch {
		case bytes.HasPrefix(line, []byte("+++")), bytes.HasPrefix(line, []byte("---")):
			code = "1" // bold
		case bytes.HasPrefix(line, []byte("+")):
			code = "32" // green
		case bytes.HasPrefix(line, []byte("-")):
			code = "31" // red
		case bytes.HasPrefix(line, []byte("@@")):
			code = "36" // cyan
		}
		text := bytes.TrimSuffix(line, []byte("\n"))
		if code == "" || len(text) == 0 {
			out.Write(line)
			continue
		}
		fmt.Fprintf(&out, "\x1b[%sm%s\x1b[0m%s", code, text, line[len(text):])
	}
	return out.Bytes()
}

// review shows, without evaluating anything, what changed since the last approval.
func (s *Sandbox) review(p Project, old *approval) {
	w := os.Stderr
	rel := func(path string) string {
		if r, err := filepath.Rel(p.Dir, path); err == nil && !strings.HasPrefix(r, "..") {
			return r
		}
		return path
	}
	if old == nil {
		fmt.Fprintf(w, "sbx: %s is new:\n", p.Dir)
		showDiff(w, "/dev/null", p.Dir+"/devenv.nix", "nothing approved", "devenv.nix")
		return
	}
	fmt.Fprintf(w, "sbx: %s changed since you approved it:\n", p.Dir)
	now, err := s.snapshot(p)
	if err != nil {
		fmt.Fprintln(w, "    its evaluation record is gone")
		return
	}
	if now.Context != old.Context {
		fmt.Fprintln(w, "    devenv or paddock itself was updated")
	}
	current := map[string]input{}
	for _, in := range now.Inputs {
		current[in.Path] = in
	}
	changed := false
	for _, was := range old.Inputs {
		is, ok := current[was.Path]
		if ok && is.Sum == was.Sum {
			continue
		}
		changed = true
		if was.Text == "" || is.Text == "" {
			fmt.Fprintf(w, "    changed: %s\n", rel(was.Path))
			continue
		}
		before := filepath.Join(s.root, "run", "review-"+strconv.Itoa(os.Getpid()))
		if os.WriteFile(before, []byte(was.Text), 0o600) == nil {
			showDiff(w, before, was.Path, "approved "+rel(was.Path), "now "+rel(was.Path))
			os.Remove(before)
		}
	}
	if !changed && now.Context == old.Context {
		fmt.Fprintln(w, "    no file changed; the approved environment left the nix store")
	}
}

// The first line of a devenv.local.yaml paddock owns.
const inputsHeader = "# Written by paddock from the \"# input <name>: <url>\" lines in devenv.nix; edits are lost.\n"

// writeInputs turns devenv.nix's "# input <name>: <url>" lines into devenv.local.yaml, which devenv merges over devenv.yaml and locks in devenv.lock.
// A devenv.local.yaml paddock did not write is left alone and refused; paddock's own is removed once no input line is left.
func writeInputs(dir string, source []byte) error {
	path := filepath.Join(dir, "devenv.local.yaml")
	have, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ours := err != nil || strings.HasPrefix(string(have), inputsHeader)
	lines := inputLine.FindAllSubmatch(source, -1)
	if len(lines) == 0 {
		if err == nil && ours {
			return os.Remove(path)
		}
		return nil
	}
	if !ours {
		return fmt.Errorf("sandbox: %s is not paddock's; delete it to use \"# input\" lines in devenv.nix", path)
	}
	var b strings.Builder
	b.WriteString(inputsHeader + "inputs:\n")
	seen := map[string]bool{}
	for _, m := range lines {
		name, url := string(m[1]), string(m[2])
		switch {
		case !inputName.MatchString(name):
			return fmt.Errorf("sandbox: devenv.nix input name %q must be a letter then letters, digits, _ or -", name)
		case seen[name]:
			return fmt.Errorf("sandbox: devenv.nix names input %q twice", name)
		case !inputURL.MatchString(url):
			return fmt.Errorf("sandbox: devenv.nix input %s has an unsupported url %q", name, url)
		}
		seen[name] = true
		fmt.Fprintf(&b, "  %s:\n    url: %q\n", name, url)
	}
	return writeChanged(path, []byte(b.String()))
}

package eval

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/fsx"
	"github.com/Quentin-M/paddock/sys"
	"gopkg.in/yaml.v3"
)

// OmpTools is the single-model built-in tool surface exposed to eval trials: no task subagents,
// no find judge model, no web_search, no eval bridge, no MCP or extensions.
var OmpTools = []string{"read", "edit", "write", "bash", "grep", "glob"}

var pinnedRoles = []string{
	"default", "smol", "slow", "plan", "task", "advisor", "commit",
	"tiny", "memory", "vision", "widget", "judge", "review", "fast", "router",
}

// RunConfig configures one paddock eval run sweep.
type RunConfig struct {
	StateDir     string
	RunID        string
	Tasks        []*Task
	Models       []string
	Trials       int
	Parallel     int
	MaxUSD       float64
	OmpBin       string
	Env          sys.Env
	GatewayEnv   map[string]string
	Judge        JudgeConfig
	Jail         Jail
	PollInterval time.Duration
	Out          io.Writer
}

// OmpOverlay builds the YAML --config overlay that disables auxiliary model callers (advisor,
// prewalk, idle compaction, read summarization) and pins every omp model role to model.
func OmpOverlay(model string) []byte {
	roles := make(map[string]string, len(pinnedRoles))
	for _, r := range pinnedRoles {
		roles[r] = model
	}
	doc := map[string]any{
		"advisor":    map[string]any{"enabled": false},
		"prewalk":    map[string]any{"enabled": false},
		"compaction": map[string]any{"idleEnabled": false},
		"read": map[string]any{
			"summarize": map[string]any{"enabled": false, "prose": false},
		},
		"modelRoles": roles,
	}
	b, _ := yaml.Marshal(doc)
	return b
}

// OmpArgs builds the headless single-model omp argv for one trial.
func OmpArgs(model, worktreeDir, sessionDir, overlayPath string, timeout time.Duration, prompt string) []string {
	secs := int(math.Ceil(timeout.Seconds()))
	if secs < 1 {
		secs = 1
	}
	return []string{
		"-p",
		"--mode", "json",
		"--model", model,
		"--smol", model,
		"--slow", model,
		"--plan", model,
		"--no-tools",
		"--tools", strings.Join(OmpTools, ","),
		"--no-extensions",
		"--no-title",
		"--no-prewalk",
		"--no-judge",
		"--no-spotlight",
		"--approval-mode", "yolo",
		"--config", overlayPath,
		"--cwd", worktreeDir,
		"--session-dir", sessionDir,
		"--max-time", strconv.Itoa(secs),
		"--",
		prompt,
	}
}

// NewRunID returns a UTC timestamp + 4-hex-char run identifier (YYYYMMDDTHHMMSSZ-xxxx).
func NewRunID() string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:])
}

type trialJob struct {
	task  *Task
	model string
	trial int
}

// Run executes all (task, model, trial) combinations with up to Parallel concurrent workers,
// writes each result.json, prints per-trial lines, and writes a final per-model summary table.
func Run(ctx context.Context, cfg RunConfig) ([]Result, error) {
	if len(cfg.Tasks) == 0 {
		return nil, errors.New("eval run: no tasks selected")
	}
	if len(cfg.Models) == 0 {
		return nil, errors.New("eval run: no models specified")
	}
	if cfg.StateDir == "" {
		return nil, errors.New("eval run: StateDir is required")
	}
	if cfg.RunID == "" {
		cfg.RunID = NewRunID()
	}
	if cfg.Trials <= 0 {
		cfg.Trials = 1
	}
	if cfg.Parallel <= 0 {
		cfg.Parallel = 4
	}
	if cfg.OmpBin == "" {
		cfg.OmpBin = "omp"
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}
	if cfg.Env == nil {
		cfg.Env = sys.OSEnv()
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}

	refDiffs := map[string]DiffStats{}
	for _, t := range cfg.Tasks {
		for _, g := range t.Graders {
			if g.Kind == "judge" {
				rd, err := ReferenceDiff(t)
				if err != nil {
					return nil, fmt.Errorf("eval run: reference diff %s: %w", t.Name, err)
				}
				refDiffs[t.Name] = rd
				break
			}
		}
	}

	jobs := make([]trialJob, 0, len(cfg.Tasks)*len(cfg.Models)*cfg.Trials)
	for k := 1; k <= cfg.Trials; k++ {
		for ti, t := range cfg.Tasks {
			for off := range cfg.Models {
				m := cfg.Models[(ti+off)%len(cfg.Models)]
				jobs = append(jobs, trialJob{task: t, model: m, trial: k})
			}
		}
	}

	var (
		mu       sync.Mutex
		nextIdx  int
		finished int
		totalUSD float64
		results  []Result
		firstErr error
	)

	workers := min(cfg.Parallel, len(jobs))
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if ctx.Err() != nil || nextIdx >= len(jobs) || (cfg.MaxUSD > 0 && totalUSD >= cfg.MaxUSD) {
					mu.Unlock()
					return
				}
				job := jobs[nextIdx]
				nextIdx++
				mu.Unlock()

				res, err := runTrial(ctx, cfg, job, refDiffs[job.task.Name])

				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				if res.ID != "" {
					results = append(results, res)
					totalUSD += res.USD
					finished++
					printTrialLine(cfg.Out, finished, len(jobs), res)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	printSummaryTable(cfg.Out, cfg.Models, results)
	return results, firstErr
}

func runTrial(ctx context.Context, cfg RunConfig, job trialJob, refDiff DiffStats) (Result, error) {
	t := job.task
	slug := ModelSlug(job.model)
	trialDir := filepath.Join(cfg.StateDir, "eval", "runs", cfg.RunID, t.Name, slug, strconv.Itoa(job.trial))
	if err := os.MkdirAll(trialDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("eval trial %s/%s/%d: %w", t.Name, job.model, job.trial, err)
	}

	started := time.Now()
	res := Result{
		V:           1,
		ID:          fmt.Sprintf("%s/%s/%s/%d", cfg.RunID, t.Name, slug, job.trial),
		Run:         cfg.RunID,
		Task:        t.Name,
		TaskVersion: t.Version,
		Suite:       t.Suite,
		Tier:        t.Tier,
		Lang:        t.Lang,
		Model:       job.model,
		Trial:       job.trial,
		Started:     started.UnixMilli(),
		Graders:     []GraderResult{},
	}

	fail := func(err error) (Result, error) {
		res.Status = StatusError
		res.Error = err.Error()
		res.Score = -4
		res.DurationMS = time.Since(started).Milliseconds()
		return res, WriteResult(filepath.Join(trialDir, "result.json"), res)
	}
	scratch, err := os.MkdirTemp("", "paddock-eval-trial-*")
	if err != nil {
		return fail(fmt.Errorf("scratch: %w", err))
	}
	defer os.RemoveAll(scratch)
	sessionDir := filepath.Join(scratch, "session")
	if err := os.Mkdir(sessionDir, 0o700); err != nil {
		return fail(fmt.Errorf("scratch: %w", err))
	}
	overlayPath := filepath.Join(scratch, "omp.yml")
	if err := os.WriteFile(overlayPath, OmpOverlay(job.model), 0o600); err != nil {
		return fail(fmt.Errorf("write overlay: %w", err))
	}
	if err := agentDir(ompHome(cfg.Env), filepath.Join(scratch, "agent")); err != nil {
		return fail(err)
	}

	wt, err := NewWorktree(t.FixtureDir)
	if err != nil {
		return fail(err)
	}
	defer wt.Close()

	status, errMsg, sp, transcript := execOmp(ctx, cfg, t, job.model, wt.Dir, scratch, overlayPath)
	if err := copyTree(sessionDir, filepath.Join(trialDir, "session")); err != nil && status == StatusDone {
		status, errMsg = StatusError, fmt.Sprintf("keep transcript: %v", err)
	}
	res.Status = status
	res.Error = errMsg
	res.USD = sp.USD
	res.Requests = sp.Requests
	res.Input = sp.Input
	res.Output = sp.Output
	res.CacheRead = sp.CacheRead
	res.DecodeTPS = sp.DecodeTPS
	res.Transcript = transcript
	if foreign := slices.DeleteFunc(slices.Clone(sp.Models), func(m string) bool { return m == job.model }); len(foreign) > 0 && res.Status == StatusDone {
		res.Status = StatusError
		res.Error = "trial called other models: " + strings.Join(foreign, ", ")
	}

	graderPaths, err := RelFiles(t.GradersDir)
	if err != nil {
		res.Status = StatusError
		res.Error = fmt.Sprintf("list graders: %v", err)
	}
	diffStats, derr := wt.Diff(graderPaths)
	if derr != nil {
		if res.Status == StatusDone {
			res.Status = StatusError
			res.Error = derr.Error()
		}
	} else {
		res.FilesChanged = diffStats.FilesChanged
		res.LOCAdded = diffStats.LOCAdded
		res.LOCRemoved = diffStats.LOCRemoved
		if err := fsx.Write(filepath.Join(trialDir, "diff.patch"), diffStats.Patch); err != nil && res.Status == StatusDone {
			res.Status = StatusError
			res.Error = err.Error()
		}
	}

	if res.Status == StatusDone {
		if err := restoreFixtureTests(wt.Dir, t.FixtureDir, t.Lang); err != nil {
			res.Status = StatusError
			res.Error = err.Error()
		} else if err := wt.Overlay(t.GradersDir); err != nil {
			res.Status = StatusError
			res.Error = err.Error()
		} else {
			res.Graders = Grade(ctx, t, wt.Dir, cfg.Env, cfg.Jail, diffStats, refDiff, cfg.Judge, false)
			res.Pass, res.Score = ComputeTaskOutcome(t.Scoring, res.Status, t.Graders, res.Graders)
		}
	}

	if res.Status != StatusDone {
		res.Score = -4
	}
	res.DurationMS = time.Since(started).Milliseconds()
	if err := WriteResult(filepath.Join(trialDir, "result.json"), res); err != nil {
		return res, err
	}
	return res, nil
}

func execOmp(ctx context.Context, cfg RunConfig, t *Task, model, worktreeDir, scratch, overlayPath string) (status, errMsg string, sp cost.Spend, transcript string) {
	sessionDir := filepath.Join(scratch, "session")
	argv := append([]string{cfg.OmpBin}, OmpArgs(model, worktreeDir, sessionDir, overlayPath, t.Timeout, t.Prompt)...)
	extra := map[string]string{"PI_CODING_AGENT_SESSION_DIR": sessionDir, "PI_NATIVES_DIR": filepath.Join(cfg.StateDir, "omp", "natives"),
		"PI_CODING_AGENT_DIR": filepath.Join(scratch, "agent")}
	if t.Lang == "zig" {
		extra["ZIG_LOCAL_CACHE_DIR"] = filepath.Join(scratch, "zig-cache")
	}
	if cfg.Jail != nil {
		jailedTools(extra, filepath.Join(scratch, "cache"))
	}
	for k, v := range cfg.GatewayEnv {
		extra[k] = v
	}
	for k, v := range t.Env {
		extra[k] = v
	}
	if cfg.Jail != nil {
		argv = cfg.Jail(argv, []string{worktreeDir, scratch}, sortedNames(extra))
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = worktreeDir
	cmd.Env = buildOmpEnv(cfg, extra)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return StatusError, fmt.Sprintf("start omp: %v", err), cost.Spend{}, ""
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	timer := time.NewTimer(t.Timeout)
	defer timer.Stop()
	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	var cmdErr error
	killed := ""
	for {
		select {
		case cmdErr = <-waitCh:
			goto done
		case <-ticker.C:
			cur, _ := sessionDirSpend(sessionDir)
			if cur.USD > t.MaxUSD {
				killed = StatusCapped
				errMsg = fmt.Sprintf("spend $%.4f exceeded max_usd $%.2f", cur.USD, t.MaxUSD)
				cmdErr = stopGroup(cmd.Process.Pid, waitCh, cfg.Jail != nil)
				goto done
			}
		case <-timer.C:
			killed = StatusTimeout
			errMsg = fmt.Sprintf("exceeded timeout %s", t.Timeout)
			cmdErr = stopGroup(cmd.Process.Pid, waitCh, cfg.Jail != nil)
			goto done
		case <-ctx.Done():
			killed = StatusError
			errMsg = ctx.Err().Error()
			cmdErr = stopGroup(cmd.Process.Pid, waitCh, cfg.Jail != nil)
			goto done
		}
	}

done:
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	sp, transcript = sessionDirSpend(sessionDir)
	switch {
	case killed != "":
		return killed, errMsg, sp, transcript
	case sp.USD > t.MaxUSD:
		return StatusCapped, fmt.Sprintf("spend $%.4f exceeded max_usd $%.2f", sp.USD, t.MaxUSD), sp, transcript
	case cmdErr != nil:
		msg := cmdErr.Error()
		if s := strings.TrimSpace(stderr.String()); s != "" {
			msg += ": " + tailBytes(s, 512)
		}
		return StatusError, msg, sp, transcript
	default:
		return StatusDone, "", sp, transcript
	}
}

func buildOmpEnv(cfg RunConfig, extra map[string]string) []string {
	e := cfg.Env.Clone()
	ensureMiseShims(e)
	for _, k := range []string{
		"OMP_PROFILE", "PI_PROFILE", "PI_CODING_AGENT_DIR", "PI_CONFIG_DIR",
		"PI_SMOL_MODEL", "PI_SLOW_MODEL", "PI_PLAN_MODEL",
	} {
		e.Unset(k)
	}
	for k, v := range extra {
		e.Set(k, v)
	}
	return e.Environ()
}

// agentShared is what a trial's omp takes from the user's: its config, gateway, rules and skills.
// Sessions, blobs, prompt history and memory stay behind, and the sandbox denies them.
var agentShared = []string{"config.yml", "models.yml", "AGENTS.md", "APPEND_SYSTEM.md", "SYSTEM.md", "skills", "rules", "agents"}

// AgentPrivate is what the user's omp agent dir holds that a trial must never read.
var AgentPrivate = []string{"sessions", "blobs", "custom-session-files", "terminal-sessions", "history.db", "agent.db"}

func ompHome(env sys.Env) string {
	if d := env.Get("PI_CODING_AGENT_DIR"); d != "" {
		return d
	}
	return filepath.Join(env.Get("HOME"), ".omp", "agent")
}

// agentDir builds a trial's own omp agent dir in dst, linking agentShared from src.
func agentDir(src, dst string) error {
	if err := os.Mkdir(dst, 0o700); err != nil {
		return fmt.Errorf("eval agent dir: %w", err)
	}
	for _, name := range agentShared {
		from := filepath.Join(src, name)
		if _, err := os.Stat(from); err != nil {
			continue
		}
		if err := os.Symlink(from, filepath.Join(dst, name)); err != nil {
			return fmt.Errorf("eval agent dir: %w", err)
		}
	}
	return nil
}

func sessionDirSpend(sessionDir string) (cost.Spend, string) {
	var files []string
	var mainFile string
	_ = filepath.WalkDir(sessionDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		files = append(files, path)
		if filepath.Dir(path) == sessionDir && mainFile == "" {
			mainFile = d.Name()
		}
		return nil
	})
	sort.Strings(files)
	var total cost.Spend
	if len(files) == 1 {
		if sp, err := cost.SessionSpend(files[0]); err == nil {
			total = sp
		}
	} else {
		seenModels := map[string]bool{}
		var tpsWeighted float64
		var tpsWeight int64
		for _, f := range files {
			sp, err := cost.SessionSpend(f)
			if err != nil {
				continue
			}
			total.USD += sp.USD
			total.Requests += sp.Requests
			total.Input += sp.Input
			total.Output += sp.Output
			total.CacheRead += sp.CacheRead
			for _, m := range sp.Models {
				if !seenModels[m] {
					seenModels[m] = true
					total.Models = append(total.Models, m)
				}
			}
			if sp.DecodeTPS != nil && sp.Output > 0 {
				tpsWeighted += *sp.DecodeTPS * float64(sp.Output)
				tpsWeight += sp.Output
			}
		}
		slices.Sort(total.Models)
		if tpsWeight > 0 {
			v := tpsWeighted / float64(tpsWeight)
			total.DecodeTPS = &v
		}
	}
	transcript := ""
	if mainFile != "" {
		transcript = "session/" + mainFile
	} else if len(files) > 0 {
		if rel, err := filepath.Rel(filepath.Dir(sessionDir), files[0]); err == nil {
			transcript = filepath.ToSlash(rel)
		}
	}
	return total, transcript
}

func printTrialLine(w io.Writer, done, total int, r Result) {
	verdict := "FAIL"
	if r.Pass {
		verdict = "PASS"
	} else if r.Status != StatusDone {
		verdict = "FAIL(" + r.Status + ")"
	}
	fmt.Fprintf(w, "[%d/%d] %s  %s  #%d  %s  score=%.2f  $%.2f  %.1fs\n",
		done, total, r.Task, r.Model, r.Trial, verdict, r.Score, r.USD, float64(r.DurationMS)/1000)
}

func printSummaryTable(w io.Writer, models []string, results []Result) {
	type agg struct {
		trials int
		pass   int
		usd    float64
	}
	byModel := make(map[string]*agg, len(models))
	for _, m := range models {
		byModel[m] = &agg{}
	}
	for _, r := range results {
		a, ok := byModel[r.Model]
		if !ok {
			a = &agg{}
			byModel[r.Model] = a
		}
		a.trials++
		if r.Pass {
			a.pass++
		}
		a.usd += r.USD
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "\nMODEL\tTRIALS\tPASS\t$")
	for _, m := range models {
		a := byModel[m]
		pct := 0.0
		if a.trials > 0 {
			pct = 100 * float64(a.pass) / float64(a.trials)
		}
		fmt.Fprintf(tw, "%s\t%d\t%d/%d (%.0f%%)\t$%.2f\n", m, a.trials, a.pass, a.trials, pct, a.usd)
	}
	_ = tw.Flush()
}

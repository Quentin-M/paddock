package swarm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/fsx"
)

var (
	validModelRe = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)
	validRefRe   = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

type SpawnRequest struct {
	ID        int64  `json:"id"`
	Room      string `json:"room"`
	Agent     string `json:"agent"`
	Role      string `json:"role"`
	Group     string `json:"group,omitempty"`
	Track     string `json:"track,omitempty"`
	Harness   string `json:"harness,omitempty"`
	Model     string `json:"model,omitempty"`
	Pinned    bool   `json:"pinned,omitempty"` // Model came from --pin and skips the router
	Retry     *Retry `json:"retry,omitempty"`  // the worker whose failed task this spawn takes over
	Workspace string `json:"workspace"`
	Brief     string `json:"brief,omitempty"`
	BaseRef   string `json:"base_ref,omitempty"`
	Status    string `json:"status"`
	WorkerPID int    `json:"worker_pid,omitempty"`
	LogPath   string `json:"log,omitempty"`
	Error     string `json:"error,omitempty"`
	Decision  string `json:"decision,omitempty"` // the routing decision that picked Model
}

type SpawnResult struct {
	Agent   string `json:"agent"`
	Harness string `json:"harness"`
	Model   string `json:"model,omitempty"`
	PID     int    `json:"pid"`
	Log     string `json:"log"`
}

// Retry is a worker whose task failed, and the pick it ran on.
type Retry struct {
	Agent    string `json:"agent"`
	Model    string `json:"model"`
	Decision string `json:"decision,omitempty"`
	// Crashed: its turn died, which says nothing about the work its model does.
	Crashed bool `json:"crashed,omitempty"`
}

// SpawnPolicy is what a spawn request may name.
type SpawnPolicy struct {
	AllowedHarnesses []string
	AllowModel       func(model string) bool
}

// ValidateSpawnRequest validates a spawn request's identifiers, model, workspace, and brief.
func ValidateSpawnRequest(req *SpawnRequest, policy SpawnPolicy) error {
	if req.Room == "" {
		req.Room = DefaultRoom
	}
	if !ValidName(req.Room) {
		return fmt.Errorf("swarm spawn: invalid room %q", req.Room)
	}
	if !ValidName(req.Agent) {
		return fmt.Errorf("swarm spawn: invalid agent %q", req.Agent)
	}
	if req.Role == "" {
		req.Role = "worker"
	}
	if !ValidName(req.Role) {
		return fmt.Errorf("swarm spawn: invalid role %q", req.Role)
	}
	if req.Group != "" && !ValidName(req.Group) {
		return fmt.Errorf("swarm spawn: invalid group %q", req.Group)
	}
	if req.Harness != "" && len(policy.AllowedHarnesses) > 0 && !slices.Contains(policy.AllowedHarnesses, req.Harness) {
		return fmt.Errorf("swarm spawn: harness %q not allowed", req.Harness)
	}
	if req.Model != "" {
		if len(req.Model) > 128 || !validModelRe.MatchString(req.Model) {
			return fmt.Errorf("swarm spawn: invalid model %q", req.Model)
		}
		if policy.AllowModel != nil && !policy.AllowModel(req.Model) {
			return fmt.Errorf("swarm spawn: model %q not in models.yaml", req.Model)
		}
	}
	if req.BaseRef != "" {
		if strings.HasPrefix(req.BaseRef, "-") || !validRefRe.MatchString(req.BaseRef) {
			return fmt.Errorf("swarm spawn: invalid base ref %q", req.BaseRef)
		}
	}
	if req.Workspace == "" {
		return errors.New("swarm spawn: --workspace is required")
	}
	ws, err := canonicalPath(req.Workspace)
	if err != nil {
		return fmt.Errorf("swarm spawn: workspace %q: %w", req.Workspace, err)
	}
	st, err := os.Stat(ws)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("swarm spawn: workspace %q is not a directory", req.Workspace)
	}
	req.Workspace = ws

	if req.Brief != "" {
		briefPath := req.Brief
		if !filepath.IsAbs(briefPath) {
			briefPath = filepath.Join(ws, briefPath)
		}
		bp, err := canonicalPath(briefPath)
		if err != nil {
			return fmt.Errorf("swarm spawn: brief %q: %w", req.Brief, err)
		}
		bst, err := os.Stat(bp)
		if err != nil || !bst.Mode().IsRegular() {
			return fmt.Errorf("swarm spawn: brief %q is not a regular file", req.Brief)
		}
		req.Brief = bp
	}
	return nil
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// laneFDEnv tells a worker that fd 3 is its workspace lane lock.
const laneFDEnv = "PADDOCK_SWARM_LANE_FD"

// The worker keeps the lane lock to itself: a turn's leftover daemon must not hold it past the
// worker's exit.
func init() {
	if os.Getenv(laneFDEnv) != "" {
		syscall.CloseOnExec(3)
		_ = os.Unsetenv(laneFDEnv)
	}
}

// lockLane takes the one-worker-per-workspace lock. It lives in stateDir so the workspace's git
// tree stays clean, and the kernel drops it when its last holder exits.
func lockLane(stateDir, workspace string) (*os.File, error) {
	ws, err := canonicalPath(workspace)
	if err != nil {
		return nil, fmt.Errorf("swarm spawn: workspace %q: %w", workspace, err)
	}
	sum := sha256.Sum256([]byte(ws))
	f, err := fsx.TryLock(filepath.Join(stateDir, "lane-locks", hex.EncodeToString(sum[:])+".lock"))
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, fmt.Errorf("swarm spawn: workspace %s already locked by an active worker", ws)
	}
	return f, err
}

// StartWorker launches a detached `paddock swarm _worker` process on the host. The worker owns its
// workspace until it exits; a verifier reads another member's workspace, so it takes no lane.
// It gets a copy of the brief, so an edit to the original cannot widen its task.
func StartWorker(paddockBin, stateDir string, env []string, req SpawnRequest) (SpawnResult, error) {
	var lane *os.File
	if req.Role != "verifier" {
		var err error
		if lane, err = lockLane(stateDir, req.Workspace); err != nil {
			return SpawnResult{}, err
		}
		defer lane.Close()
	}

	logPath := LogPath(stateDir, req.Room, req.Agent)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return SpawnResult{}, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return SpawnResult{}, err
	}
	defer logFile.Close()

	argv := []string{
		"swarm", "_worker",
		"--room", req.Room,
		"--as", req.Agent,
		"--role", req.Role,
		"--workspace", req.Workspace,
	}
	if req.Group != "" {
		argv = append(argv, "--group", req.Group)
	}
	if req.Track != "" {
		argv = append(argv, "--track", req.Track)
	}
	if req.Harness != "" {
		argv = append(argv, "--harness", req.Harness)
	}
	if req.Model != "" {
		argv = append(argv, "--model", req.Model)
	}
	if req.Brief != "" {
		frozen, err := freezeBrief(req.Brief, logPath)
		if err != nil {
			return SpawnResult{}, err
		}
		argv = append(argv, "--brief", frozen)
	}
	if req.BaseRef != "" {
		argv = append(argv, "--base", req.BaseRef)
	}
	if req.Decision != "" {
		argv = append(argv, "--decision", req.Decision)
	}

	cmd := exec.Command(paddockBin, argv...)
	cmd.Dir = req.Workspace
	cmd.Env = workerEnv(env, req.Room, req.Agent)
	if lane != nil {
		cmd.Env = append(cmd.Env, laneFDEnv+"=3")
		cmd.ExtraFiles = []*os.File{lane}
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return SpawnResult{}, fmt.Errorf("swarm spawn: start worker: %w", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return SpawnResult{
		Agent:   req.Agent,
		Harness: req.Harness,
		Model:   req.Model,
		PID:     pid,
		Log:     logPath,
	}, nil
}

// freezeBrief copies brief beside the worker's log, under a name its text determines: two spawns
// share a path only when their briefs are identical.
func freezeBrief(brief, logPath string) (string, error) {
	data, err := os.ReadFile(brief)
	if err != nil {
		return "", fmt.Errorf("swarm spawn: read brief: %w", err)
	}
	sum := sha256.Sum256(data)
	frozen := fmt.Sprintf("%s-%s.brief.md", strings.TrimSuffix(logPath, ".log"), hex.EncodeToString(sum[:8]))
	if err := os.WriteFile(frozen, data, 0o600); err != nil {
		return "", fmt.Errorf("swarm spawn: freeze brief: %w", err)
	}
	return frozen, nil
}

// workerEnv is the coordinator's environment for a worker on the host: without the markers of
// the session it came from (sandbox, herdr pane), and with its own swarm identity.
func workerEnv(env []string, room, agent string) []string {
	drop := []string{"SBX_SESSION", "SBX_SANDBOXED", "SWARM_ROOM", "SWARM_AGENT", "HC_TERMINAL_ID"}
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(drop, k) {
			out = append(out, kv)
		}
	}
	return append(out, "SWARM_ROOM="+room, "SWARM_AGENT="+agent)
}

// Steer delivers an urgent message or an abort signal to a running turn.
type Steer struct {
	Text  string
	Abort bool
	Ack   chan<- error
}

// Turn describes one agent turn passed to a TurnRunner.
type Turn struct {
	Prompt    string
	SessionID string
	Resume    bool
	Steer     <-chan Steer
}

// TurnRunner runs one agent turn.
type TurnRunner func(ctx context.Context, t Turn) error

// abortTimeout is how long the urgent watcher waits for an in-band abort before cancelling the turn.
var abortTimeout = 10 * time.Second

type WorkerConfig struct {
	Store   *Store
	Journal *Journal // nil: journal nothing
	Req     SpawnRequest
	LogPath string
	RunTurn TurnRunner
}

// RunWorkerLoop joins the room, runs the initial brief turn, and then loops on Store.Wait
// until a done/stop message arrives or ctx is cancelled.
func RunWorkerLoop(ctx context.Context, cfg WorkerConfig) error {
	s := cfg.Store
	req := cfg.Req

	// A finished member, one idle past ColdAfter, or one given another brief starts a fresh
	// conversation. Only a member that stopped mid-task with a warm cache resumes.
	prior, err := s.GetMember(ctx, req.Room, req.Agent)
	over := err == nil && (prior.State == "retired" || prior.Brief != req.Brief || s.nowMs()-prior.StateSince >= ColdAfter.Milliseconds())
	member, err := s.Join(ctx, JoinOpts{
		Room:      req.Room,
		Agent:     req.Agent,
		Role:      req.Role,
		Group:     req.Group,
		Track:     req.Track,
		Harness:   req.Harness,
		Model:     req.Model,
		Workspace: req.Workspace,
		Brief:     req.Brief,
		PID:       os.Getpid(),
		OneTask:   true,
		Decision:  req.Decision,
	})
	if err != nil {
		return err
	}

	// A member with a session id ran before: a respawn resumes that conversation.
	sid := member.SessionID
	if over {
		sid = ""
	}
	resume := sid != ""
	if sid == "" {
		sid = newUUID()
	}
	notes, _ := s.Notes(ctx, req.Room, req.Agent)
	prompt, err := buildInitialPrompt(req, notes, resume)
	if err != nil {
		_ = s.SetState(ctx, req.Room, req.Agent, "blocked", err.Error())
		return err
	}
	doing := "reading the brief"
	for {
		before, err := s.lastMessageID(ctx, req.Room)
		if err != nil {
			return err
		}
		preempted, pending, turnErr := runOneTurn(ctx, cfg, prompt, sid, resume, doing)
		if turnErr == nil {
			if !resume {
				resume = true
				_ = s.SetSessionID(ctx, req.Room, req.Agent, sid)
			}
			if !preempted {
				_ = s.SetState(ctx, req.Room, req.Agent, "idle", "")
			}
		}
		if len(pending) > 0 {
			_ = s.MarkUrgent(ctx, req.Room, req.Agent, pending[len(pending)-1].ID)
			prompt = buildWakePrompt(req, pending)
			last := pending[len(pending)-1]
			if doing = last.Topic; doing == "" {
				doing = "replying to " + last.From
			}
			continue
		}
		asked, err := s.awaitsAnswer(ctx, req.Room, req.Agent, before)
		if err != nil {
			return err
		}
		// A turn that ends with no open question or failure is finished: retire, then take only what already arrived.
		var msgs []Message
		var code int
		if asked || turnErr != nil {
			msgs, code, err = s.Wait(ctx, ReadOpts{Room: req.Room, Agent: req.Agent, Timeout: ColdAfter})
		} else {
			if err = s.SetState(ctx, req.Room, req.Agent, "retired", "done"); err == nil {
				if !preempted && cfg.Journal != nil {
					_ = cfg.Journal.Outcome(ctx, req.Decision, map[string]any{"exit_code": 0})
				}
				var wake bool
				if _, wake, _, _, err = s.fetchUnread(ctx, ReadOpts{Room: req.Room, Agent: req.Agent}); err == nil && wake {
					msgs, code, err = s.Wait(ctx, ReadOpts{Room: req.Room, Agent: req.Agent})
				}
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				_ = s.SetState(context.Background(), req.Room, req.Agent, "retired", "cancelled")
				return nil
			}
			return err
		}
		if code == ExitShutdown {
			_ = s.SetState(ctx, req.Room, req.Agent, "retired", endedAs(turnErr, ""))
			return nil
		}
		if code == ExitTimeout || len(msgs) == 0 {
			return s.SetState(ctx, req.Room, req.Agent, "retired", endedAs(turnErr, "done"))
		}
		prompt = buildWakePrompt(req, msgs)
		last := msgs[len(msgs)-1]
		if doing = last.Topic; doing == "" {
			doing = "replying to " + last.From
		}
	}
}

// turnFailed is what a member whose turn died was doing, kept when it retires so that a retry knows.
const turnFailed = "turn failed"

func endedAs(turnErr error, doing string) string {
	if turnErr != nil {
		return turnFailed
	}
	return doing
}

// runOneTurn runs one turn, watches for urgent messages to steer or preempt it, then journals what
// it graded: a failed turn fails the member's own pick, and each verdict the member posted during
// the turn grades the picks it names. The loop runs on the host, so these outcomes never come from
// inside a sandbox.
func runOneTurn(ctx context.Context, cfg WorkerConfig, prompt, sid string, resume bool, doing string) (preempted bool, pending []Message, err error) {
	s, j, req := cfg.Store, cfg.Journal, cfg.Req
	_ = s.SetState(ctx, req.Room, req.Agent, "working", doing)

	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()

	// A turn can run far past PresenceTTL; the loop is alive, so keep the member present.
	turnDone := make(chan struct{})
	go func() {
		t := time.NewTicker(s.heartbeat)
		defer t.Stop()
		for {
			select {
			case <-turnDone:
				return
			case <-t.C:
				_ = s.TouchPresence(context.Background(), req.Room, req.Agent)
			}
		}
	}()

	steerCh := make(chan Steer)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		interval := s.pollInterval
		if interval <= 0 {
			interval = 200 * time.Millisecond
		}
		t := time.NewTicker(interval)
		defer t.Stop()

		sendAbort := func() {
			timer := time.NewTimer(abortTimeout)
			defer timer.Stop()
			ack := make(chan error, 1)
			select {
			case steerCh <- Steer{Abort: true, Ack: ack}:
				preempted = true
			case <-turnDone:
				return
			case <-timer.C:
				preempted = true
				cancelTurn()
				return
			}
			select {
			case ackErr := <-ack:
				if ackErr != nil {
					cancelTurn()
					return
				}
			case <-turnDone:
				return
			case <-timer.C:
				cancelTurn()
				return
			}
			select {
			case <-turnDone:
			case <-timer.C:
				cancelTurn()
			}
		}

		// steer hands msgs to the runner and waits for its ack; a stalled runner counts as a refusal.
		steer := func(msgs []Message) error {
			timer := time.NewTimer(abortTimeout)
			defer timer.Stop()
			ack := make(chan error, 1)
			select {
			case steerCh <- Steer{Text: buildWakePrompt(req, msgs), Ack: ack}:
			case <-turnDone:
				return errTurnClosing
			case <-timer.C:
				return errors.New("runner took no steer")
			}
			select {
			case err := <-ack:
				return err
			case <-turnDone:
			case <-timer.C:
			}
			select {
			case err := <-ack:
				return err
			default:
			}
			select {
			case <-turnDone:
				return errTurnClosing
			default:
				return errors.New("runner never acked the steer")
			}
		}

		for {
			select {
			case <-turnDone:
				return
			case <-t.C:
				msgs, uerr := s.UrgentPending(turnCtx, req.Room, req.Agent)
				if uerr != nil || len(msgs) == 0 {
					continue
				}
				if slices.ContainsFunc(msgs, func(m Message) bool { return m.Kind == "stop" }) {
					sendAbort()
					return
				}
				err := steer(msgs)
				if err == nil {
					_ = s.MarkUrgent(context.Background(), req.Room, req.Agent, msgs[len(msgs)-1].ID)
					continue
				}
				if errors.Is(err, errTurnClosing) {
					return
				}
				pending = msgs
				sendAbort()
				return
			}
		}
	}()

	runErr := cfg.RunTurn(turnCtx, Turn{
		Prompt:    prompt,
		SessionID: sid,
		Resume:    resume,
		Steer:     steerCh,
	})
	close(turnDone)
	<-watcherDone

	if preempted {
		return true, pending, nil
	}
	if runErr == nil {
		return false, nil, nil
	}
	_ = s.SetState(ctx, req.Room, req.Agent, "blocked", turnFailed)
	if j != nil {
		code := 1
		if exit, ok := errors.AsType[*exec.ExitError](runErr); ok {
			code = exit.ExitCode()
		}
		_ = j.Outcome(ctx, req.Decision, map[string]any{"exit_code": code})
	}
	_, _ = s.Send(ctx, SendOpts{
		Room: req.Room,
		From: req.Agent,
		To:   "coordinator",
		Kind: "system",
		Body: fmt.Sprintf("worker %s turn failed: %v\nlog: %s\nfix the cause if it is not a passing one, then spawn a new id with --retry-of %s: it runs on the same model tier", req.Agent, runErr, cfg.LogPath, req.Agent),
	})
	return false, nil, runErr
}

// roomRules is what every worker turn needs to talk to the room. SWARM_ROOM and SWARM_AGENT are
// set in its shell, so commands need no --room or --from.
const roomRules = `Talk to the room with the paddock swarm CLI (SWARM_ROOM and SWARM_AGENT are set):
  paddock swarm send --to coordinator --topic <slug> - <<'EOF'
  1. what you did, with paths, SHAs and test output
  EOF
  paddock swarm state working --doing "<what>"     (or waiting, blocked)
  paddock swarm notes -  <<'EOF' ... EOF          (what a restarted session must remember)
Address only who must act (--to, at most 2); --cc or --kind fyi for who only needs to know.
Ask with --kind question. A verifier posts --kind verdict --sha SHA --status PASS|CHANGES_NEEDED.
You do one task. When your turn ends you are retired, unless you asked a --kind question in it:
then you are woken by the answer, if it comes within 5 minutes. Wait for your own builds and checks
inside the turn.
`

func buildInitialPrompt(req SpawnRequest, notes string, resume bool) (string, error) {
	var b strings.Builder
	if resume {
		fmt.Fprintf(&b, "You were restarted as swarm member %q (role %s) in room %q. Pick up where you left off.\n", req.Agent, req.Role, req.Room)
	} else {
		fmt.Fprintf(&b, "You are swarm member %q (role %s) in room %q.\n", req.Agent, req.Role, req.Room)
	}
	fmt.Fprintf(&b, "Workspace: %s\n", req.Workspace)
	if req.Track != "" {
		fmt.Fprintf(&b, "Track: %s\n", req.Track)
	}
	if req.BaseRef != "" {
		fmt.Fprintf(&b, "Base ref: %s\n", req.BaseRef)
	}
	b.WriteString("\n" + roomRules)
	if notes != "" {
		b.WriteString("\n--- YOUR NOTES ---\n" + notes + "\n")
	}
	if req.Brief != "" {
		data, err := os.ReadFile(req.Brief)
		if err != nil {
			return "", fmt.Errorf("read brief %s: %w", req.Brief, err)
		}
		b.WriteString("\n--- BRIEF ---\n")
		b.Write(data)
		b.WriteString("\n")
	}
	return b.String(), nil
}

func buildWakePrompt(req SpawnRequest, msgs []Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "New messages in swarm room %q for %q:\n\n", req.Room, req.Agent)
	for _, m := range msgs {
		b.WriteString(FormatMessage(m))
		b.WriteString("\n")
	}
	b.WriteString("Act on what is addressed to you, then reply with paddock swarm send if someone waits on you.\n")
	return b.String()
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

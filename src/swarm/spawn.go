package swarm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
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
	ID          int64  `json:"id"`
	Room        string `json:"room"`
	Agent       string `json:"agent"`
	Role        string `json:"role"`
	Group       string `json:"group,omitempty"`
	Track       string `json:"track,omitempty"`
	Harness     string `json:"harness,omitempty"`
	Model       string `json:"model,omitempty"`
	Workspace   string `json:"workspace"`
	Brief       string `json:"brief,omitempty"`
	BaseRef     string `json:"base_ref,omitempty"`
	LauncherPID int    `json:"launcher_pid,omitempty"`
	Status      string `json:"status"`
	WorkerPID   int    `json:"worker_pid,omitempty"`
	LogPath     string `json:"log,omitempty"`
	Error       string `json:"error,omitempty"`
	Decision    string `json:"decision,omitempty"` // the routing decision that picked Model
}

type SpawnResult struct {
	Agent   string `json:"agent"`
	Harness string `json:"harness"`
	Model   string `json:"model,omitempty"`
	PID     int    `json:"pid"`
	Log     string `json:"log"`
}

// SpawnPolicy is what a spawn request may name. A nil predicate allows any path: the host CLI,
// where the user is the one asking. The relay for a sandboxed coordinator sets both, so it can
// only start workers in places that coordinator could already reach.
type SpawnPolicy struct {
	AllowedHarnesses []string
	AllowWorkspace   func(path string) bool
	AllowBrief       func(path string) bool
	AllowModel       func(model string) bool
}

// ValidateSpawnRequest enforces the security boundary on spawn requests, especially those
// submitted from inside a sandbox via spawn_requests.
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
	if policy.AllowWorkspace != nil && !policy.AllowWorkspace(ws) {
		return fmt.Errorf("swarm spawn: workspace %q is outside what the coordinator's sandbox may write", ws)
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
		if policy.AllowBrief != nil && !under(bp, ws) && !policy.AllowBrief(bp) {
			return fmt.Errorf("swarm spawn: brief %q is outside what the coordinator's sandbox may read", bp)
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

func under(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

// EnqueueSpawn inserts a pending spawn request for a host-side launcher relay.
func (s *Store) EnqueueSpawn(ctx context.Context, req SpawnRequest) (int64, error) {
	if req.Room == "" {
		req.Room = DefaultRoom
	}
	now := s.nowMs()
	var id int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.ensureRoomTx(ctx, tx, req.Room); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO spawn_requests(room, agent, role, grp, track, harness, model, workspace, brief, base_ref, launcher_pid, status, created_at, updated_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
			req.Room, req.Agent, req.Role, req.Group, req.Track, req.Harness, req.Model,
			req.Workspace, req.Brief, req.BaseRef, req.LauncherPID, now, now)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		if err != nil {
			return err
		}
		req.ID = id
		req.Status = "pending"
		_, err = s.appendEventTx(ctx, tx, "local", req.Room, "spawn", req)
		return err
	})
	return id, err
}

// WaitSpawn blocks until spawn request id transitions out of pending.
func (s *Store) WaitSpawn(ctx context.Context, id int64, timeout time.Duration) (SpawnRequest, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	interval := s.pollInterval
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	for {
		var r SpawnRequest
		err := s.db.QueryRowContext(ctx, `
			SELECT id, room, agent, role, grp, track, harness, model, workspace, brief, base_ref, launcher_pid, status, worker_pid, log_path, error
			FROM spawn_requests WHERE id = ?`, id).Scan(
			&r.ID, &r.Room, &r.Agent, &r.Role, &r.Group, &r.Track, &r.Harness, &r.Model,
			&r.Workspace, &r.Brief, &r.BaseRef, &r.LauncherPID, &r.Status, &r.WorkerPID, &r.LogPath, &r.Error)
		if err != nil {
			return SpawnRequest{}, err
		}
		if r.Status != "pending" {
			if r.Status == "failed" {
				return r, errors.New(r.Error)
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			_ = s.CompleteSpawn(context.Background(), id, "failed", SpawnResult{}, "host relay did not answer")
			return SpawnRequest{}, fmt.Errorf("swarm spawn: timed out waiting for host launcher relay (pid %d)", r.LauncherPID)
		case <-time.After(interval):
		}
	}
}

// ClaimPendingSpawns fetches pending spawn requests targeting launcherPID (or 0).
func (s *Store) ClaimPendingSpawns(ctx context.Context, launcherPID int) ([]SpawnRequest, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, room, agent, role, grp, track, harness, model, workspace, brief, base_ref, launcher_pid, status, worker_pid, log_path, error
		FROM spawn_requests
		WHERE status = 'pending' AND launcher_pid = ?
		ORDER BY id ASC`, launcherPID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpawnRequest
	for rows.Next() {
		var r SpawnRequest
		if err := rows.Scan(
			&r.ID, &r.Room, &r.Agent, &r.Role, &r.Group, &r.Track, &r.Harness, &r.Model,
			&r.Workspace, &r.Brief, &r.BaseRef, &r.LauncherPID, &r.Status, &r.WorkerPID, &r.LogPath, &r.Error); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CompleteSpawn(ctx context.Context, id int64, status string, res SpawnResult, errMsg string) error {
	now := s.nowMs()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE spawn_requests SET status = ?, harness = COALESCE(NULLIF(?, ''), harness), model = COALESCE(NULLIF(?, ''), model),
				worker_pid = ?, log_path = ?, error = ?, updated_at = ?
			WHERE id = ?`, status, res.Harness, res.Model, res.PID, res.Log, errMsg, now, id); err != nil {
			return err
		}
		var room, agent string
		_ = tx.QueryRowContext(ctx, `SELECT room, agent FROM spawn_requests WHERE id = ?`, id).Scan(&room, &agent)
		_, err := s.appendEventTx(ctx, tx, "local", room, "spawn", map[string]any{
			"id": id, "room": room, "agent": agent, "status": status, "worker_pid": res.PID, "error": errMsg,
		})
		return err
	})
}

// RunRelay watches spawn_requests for launcherPID until ctx is cancelled, validating each
// request against policy and launching it with starter.
func (s *Store) RunRelay(ctx context.Context, launcherPID int, policy SpawnPolicy, starter func(SpawnRequest) (SpawnResult, error)) {
	interval := s.pollInterval
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reqs, err := s.ClaimPendingSpawns(ctx, launcherPID)
			if err != nil {
				continue
			}
			for _, req := range reqs {
				if err := ValidateSpawnRequest(&req, policy); err != nil {
					_ = s.CompleteSpawn(ctx, req.ID, "failed", SpawnResult{}, err.Error())
					continue
				}
				res, err := starter(req)
				if err != nil {
					_ = s.CompleteSpawn(ctx, req.ID, "failed", SpawnResult{}, err.Error())
					continue
				}
				_ = s.CompleteSpawn(ctx, req.ID, "running", res, "")
			}
		}
	}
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
		argv = append(argv, "--brief", req.Brief)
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

// RelayEnv carries the host launcher's pid into its sandbox: `paddock swarm spawn` there queues
// its request for that launcher. RequireSandboxEnv makes every launch a worker starts refuse to
// run outside a sandbox.
const (
	RelayEnv          = "PADDOCK_SWARM_RELAY_PID"
	RequireSandboxEnv = "PADDOCK_SWARM_REQUIRE_SANDBOX"
)

// workerEnv is the coordinator's environment for a worker on the host: without the markers of
// the session it came from (sandbox, relay, herdr pane), with its own identity, and pinned to
// sandboxed launches.
func workerEnv(env []string, room, agent string) []string {
	drop := []string{"SBX_SESSION", "SBX_SANDBOXED", RelayEnv, RequireSandboxEnv, TurnTokenEnv, "SWARM_ROOM", "SWARM_AGENT", "HC_TERMINAL_ID"}
	out := make([]string, 0, len(env)+3)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(drop, k) {
			out = append(out, kv)
		}
	}
	return append(out, "SWARM_ROOM="+room, "SWARM_AGENT="+agent, RequireSandboxEnv+"=1")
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
	Token     string
	Steer     <-chan Steer
}

// TurnRunner runs one agent turn; Turn.Token goes into that turn's environment only, as TurnTokenEnv.
type TurnRunner func(ctx context.Context, t Turn) error

// abortTimeout is how long the urgent watcher waits for an in-band abort before cancelling the turn.
var abortTimeout = 10 * time.Second

// TurnTokenEnv carries a turn's secret into its sandbox: `paddock swarm send` there proves its
// posts with it, and no other session ever holds it.
const TurnTokenEnv = "SWARM_TURN_TOKEN"

type WorkerConfig struct {
	Store   *Store
	Journal *Journal // nil: grade nothing
	Req     SpawnRequest
	LogPath string
	RunTurn TurnRunner
}

// RunWorkerLoop joins the room, runs the initial brief turn, and then loops on Store.Wait
// until a done/stop message arrives or ctx is cancelled.
func RunWorkerLoop(ctx context.Context, cfg WorkerConfig) error {
	s := cfg.Store
	req := cfg.Req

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
		Decision:  req.Decision,
	})
	if err != nil {
		return err
	}

	// A member with a session id ran before: a respawn resumes that conversation.
	sid := member.SessionID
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
		msgs, code, err := s.Wait(ctx, ReadOpts{Room: req.Room, Agent: req.Agent})
		if err != nil {
			if ctx.Err() != nil {
				_ = s.SetState(context.Background(), req.Room, req.Agent, "retired", "cancelled")
				return nil
			}
			return err
		}
		if code == ExitShutdown {
			_ = s.SetState(ctx, req.Room, req.Agent, "retired", "")
			return nil
		}
		if len(msgs) == 0 {
			continue
		}
		prompt = buildWakePrompt(req, msgs)
		last := msgs[len(msgs)-1]
		if doing = last.Topic; doing == "" {
			doing = "replying to " + last.From
		}
	}
}

// runOneTurn runs one turn, watches for urgent messages to steer or preempt it, then journals what
// it graded: a failed turn fails the member's own pick, and each verdict the member posted during
// the turn grades the picks it names. The loop runs on the host, so these outcomes never come from
// inside a sandbox.
func runOneTurn(ctx context.Context, cfg WorkerConfig, prompt, sid string, resume bool, doing string) (preempted bool, pending []Message, err error) {
	s, j, req := cfg.Store, cfg.Journal, cfg.Req
	_ = s.SetState(ctx, req.Room, req.Agent, "working", doing)
	mark, _ := s.LastID(ctx, req.Room)
	token := randomID() + randomID()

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
		Token:     token,
		Steer:     steerCh,
	})
	close(turnDone)
	<-watcherDone

	if j != nil {
		if verdicts, verr := s.Verdicts(ctx, req.Room, req.Agent, token, mark); verr == nil {
			_ = j.GradeVerdicts(ctx, s, verdicts)
		}
	}
	if preempted {
		return true, pending, nil
	}
	if runErr == nil {
		return false, nil, nil
	}
	_ = s.SetState(ctx, req.Room, req.Agent, "blocked", "turn failed")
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
		Body: fmt.Sprintf("worker %s turn failed: %v\nlog: %s", req.Agent, runErr, cfg.LogPath),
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
End your turn when you are waiting: you are woken when a message for you arrives.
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

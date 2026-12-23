package swarm

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLaneLock(t *testing.T) {
	state, ws := t.TempDir(), t.TempDir()
	lane, err := lockLane(state, ws)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(ws, link); err != nil {
		t.Fatal(err)
	}
	if _, err := lockLane(state, link); err == nil || !strings.Contains(err.Error(), "already locked by an active worker") {
		t.Fatalf("second lock = %v, want busy", err)
	}
	lane.Close()
	lane, err = lockLane(state, ws)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	lane.Close()
	if ents, _ := os.ReadDir(ws); len(ents) != 0 {
		t.Fatalf("workspace dirtied: %v", ents)
	}
}

func TestStartWorkerHoldsLaneUntilExit(t *testing.T) {
	state, ws := t.TempDir(), t.TempDir()
	bin := filepath.Join(t.TempDir(), "paddock")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	req := SpawnRequest{Room: "r", Agent: "w", Role: "worker", Workspace: ws}
	res, err := StartWorker(bin, state, os.Environ(), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(res.PID, syscall.SIGKILL) })
	req.Agent = "w2"
	if _, err := StartWorker(bin, state, os.Environ(), req); err == nil || !strings.Contains(err.Error(), "already locked") {
		t.Fatalf("spawn into a busy workspace = %v, want busy", err)
	}
	verifier, err := StartWorker(bin, state, os.Environ(), SpawnRequest{Room: "r", Agent: "v", Role: "verifier", Workspace: ws})
	if err != nil {
		t.Fatalf("verifier beside the worker: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(verifier.PID, syscall.SIGKILL) })
	if err := syscall.Kill(res.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		lane, err := lockLane(state, ws)
		if err == nil {
			lane.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lane still held after the worker died: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

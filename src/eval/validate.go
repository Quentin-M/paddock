package eval

import (
	"context"
	"fmt"

	"github.com/Quentin-M/paddock/sys"
)

// Validate verifies that task's bare fixture fails at least one required cmd/bench grader and
// that fixture+reference passes every cmd/bench grader (judge graders are skipped).
func Validate(t *Task) error {
	return ValidateContext(context.Background(), t, sys.OSEnv())
}

// ValidateContext is Validate with an explicit context and base environment.
func ValidateContext(ctx context.Context, t *Task, baseEnv sys.Env) error {
	hasRequired := false
	reqByName := map[string]bool{}
	for _, g := range t.Graders {
		if g.Kind == "judge" {
			continue
		}
		reqByName[g.Name] = g.Required
		if g.Required {
			hasRequired = true
		}
	}
	if !hasRequired {
		return fmt.Errorf("validate %s: task has no required cmd/bench grader", t.Name)
	}

	wtFix, err := NewWorktree(t.FixtureDir)
	if err != nil {
		return fmt.Errorf("validate %s fixture: %w", t.Name, err)
	}
	defer wtFix.Close()
	if err := wtFix.Overlay(t.GradersDir); err != nil {
		return fmt.Errorf("validate %s fixture: %w", t.Name, err)
	}
	fixRes := Grade(ctx, t, wtFix.Dir, baseEnv, nil, DiffStats{}, DiffStats{}, JudgeConfig{}, true)
	reqFailed := false
	for _, r := range fixRes {
		if reqByName[r.Name] && !r.Pass {
			reqFailed = true
			break
		}
	}
	if !reqFailed {
		return fmt.Errorf("validate %s: bare fixture passed all required graders", t.Name)
	}

	wtRef, err := NewWorktree(t.FixtureDir)
	if err != nil {
		return fmt.Errorf("validate %s reference: %w", t.Name, err)
	}
	defer wtRef.Close()
	if err := wtRef.Overlay(t.ReferenceDir); err != nil {
		return fmt.Errorf("validate %s reference: %w", t.Name, err)
	}
	if err := wtRef.Overlay(t.GradersDir); err != nil {
		return fmt.Errorf("validate %s reference: %w", t.Name, err)
	}
	refRes := Grade(ctx, t, wtRef.Dir, baseEnv, nil, DiffStats{}, DiffStats{}, JudgeConfig{}, true)
	for _, r := range refRes {
		if !r.Pass {
			return fmt.Errorf("validate %s: reference failed grader %q: %s", t.Name, r.Name, r.Detail)
		}
	}
	return nil
}

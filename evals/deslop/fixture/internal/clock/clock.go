// Package clock provides an extensible time-source abstraction layer for the
// TTL cache subsystem. Callers may supply either the default wall-clock
// provider or a deterministic function-backed provider for unit tests and
// replay environments.
package clock

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Sentinel errors returned by clock registration and lookup operations.
var (
	ErrNilClock      = errors.New("clock: provider must not be nil")
	ErrClockNotFound = errors.New("clock: named provider not registered")
	ErrEmptyName     = errors.New("clock: provider name must not be empty")
)

// Provider abstracts time acquisition so that cache expiration checks remain
// decoupled from direct calls to time.Now.
type Provider interface {
	// Now returns the current instant according to this clock provider.
	Now() time.Time
	// Name returns a human-readable identifier for diagnostics and telemetry.
	Name() string
}

// SystemClock delegates time queries directly to the Go runtime wall clock.
type SystemClock struct {
	label string
}

// NewSystemClock constructs a SystemClock with the default diagnostic label.
func NewSystemClock() *SystemClock {
	return &SystemClock{label: "system"}
}

// Now returns the current local time via time.Now.
func (c *SystemClock) Now() time.Time {
	return time.Now()
}

// Name returns the diagnostic label associated with this SystemClock.
func (c *SystemClock) Name() string {
	if c == nil || c.label == "" {
		return "system"
	}
	return c.label
}

// FuncClock adapts an arbitrary func() time.Time callback into a Provider.
type FuncClock struct {
	fn    func() time.Time
	label string
}

// NewFuncClock wraps fn as a Provider. If fn is nil, time.Now is used as a
// safe fallback so callers never observe a nil-function panic.
func NewFuncClock(fn func() time.Time) *FuncClock {
	if fn == nil {
		fn = time.Now
	}
	return &FuncClock{
		fn:    fn,
		label: "func",
	}
}

// Now invokes the underlying time callback.
func (c *FuncClock) Now() time.Time {
	if c == nil || c.fn == nil {
		return time.Now()
	}
	return c.fn()
}

// Name returns the diagnostic label for this FuncClock.
func (c *FuncClock) Name() string {
	if c == nil || c.label == "" {
		return "func"
	}
	return c.label
}

// Registry maintains a concurrency-safe directory of named clock providers.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewRegistry creates a Registry pre-populated with the default system clock.
func NewRegistry() *Registry {
	r := &Registry{
		providers: make(map[string]Provider),
	}
	r.providers["system"] = NewSystemClock()
	return r
}

// Register binds name to provider in the registry after validating inputs.
func (r *Registry) Register(name string, p Provider) error {
	if name == "" {
		return ErrEmptyName
	}
	if p == nil {
		return ErrNilClock
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[name] = p
	return nil
}

// Resolve looks up a previously registered clock provider by name.
func (r *Registry) Resolve(name string) (Provider, error) {
	if name == "" {
		return nil, ErrEmptyName
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrClockNotFound, name)
	}
	return p, nil
}

// DefaultRegistry is the process-wide default clock registry.
var DefaultRegistry = NewRegistry()

// Adapter bridges a Provider back to a plain func() time.Time signature.
type Adapter struct {
	provider Provider
}

// NewAdapter constructs an Adapter around p, defaulting to SystemClock if nil.
func NewAdapter(p Provider) *Adapter {
	if p == nil {
		p = NewSystemClock()
	}
	return &Adapter{provider: p}
}

// Now delegates to the wrapped Provider.
func (a *Adapter) Now() time.Time {
	return a.provider.Now()
}

// Name delegates to the wrapped Provider.
func (a *Adapter) Name() string {
	return a.provider.Name()
}

package ttlcache

import (
	"errors"
	"fmt"
)

// Internal sentinel errors produced by configuration validation, factory
// construction, and backend storage adapters.
var (
	errInvalidConfig       = errors.New("ttlcache: invalid cache configuration")
	errNegativeCapacity    = errors.New("ttlcache: negative capacity rejected in strict mode")
	errNegativeTTL         = errors.New("ttlcache: negative TTL rejected in strict mode")
	errUnsupportedStrategy = errors.New("ttlcache: unsupported eviction strategy")
	errBackendUnavailable  = errors.New("ttlcache: storage backend is not initialized")
	errCacheClosed         = errors.New("ttlcache: operation attempted on closed cache")
	errNilClockProvider    = errors.New("ttlcache: clock provider must not be nil")
	errNilMetricsCollector = errors.New("ttlcache: metrics collector must not be nil")
)

// cacheError wraps an internal error with operational context for structured
// diagnostics and error chain inspection.
type cacheError struct {
	op  string
	err error
}

// Error formats the operation name and underlying error message.
func (e *cacheError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.op == "" {
		return e.err.Error()
	}
	return fmt.Sprintf("ttlcache %s: %v", e.op, e.err)
}

// Unwrap exposes the underlying sentinel error for errors.Is / errors.As.
func (e *cacheError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func wrapError(op string, err error) error {
	if err == nil {
		return nil
	}
	return &cacheError{op: op, err: err}
}

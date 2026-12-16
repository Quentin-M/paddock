package ttlcache

import (
	"fmt"
	"time"

	"ttlcache/internal/clock"
	"ttlcache/internal/evict"
	"ttlcache/internal/metrics"
)

// cacheConfig consolidates all tunable parameters for a cache instance.
// Several fields exist for planned enterprise features (sharding, background
// janitor loops, memory ceilings, eviction hooks, and strict validation) that
// default to passive/disabled settings under the standard constructors.
type cacheConfig struct {
	maxEntries       int
	defaultTTL       time.Duration
	clockProvider    clock.Provider
	strategy         evict.StrategyKind
	metricsCollector metrics.Collector
	enableMetrics    bool
	strictMode       bool
	shardCount       int
	cleanupInterval  time.Duration
	maxMemoryBytes   int64
	name             string
}

// option mutates a cacheConfig during builder initialization.
type option func(*cacheConfig)

func defaultConfig() cacheConfig {
	return cacheConfig{
		maxEntries:       0,
		defaultTTL:       0,
		clockProvider:    clock.NewSystemClock(),
		strategy:         evict.StrategyLRU,
		metricsCollector: metrics.NewAtomicCollector(),
		enableMetrics:    true,
		strictMode:       false,
		shardCount:       1,
		cleanupInterval:  0,
		maxMemoryBytes:   0,
		name:             "default",
	}
}

func withMaxEntries(n int) option {
	return func(cfg *cacheConfig) {
		cfg.maxEntries = n
	}
}

func withDefaultTTL(ttl time.Duration) option {
	return func(cfg *cacheConfig) {
		cfg.defaultTTL = ttl
	}
}

func withClockProvider(p clock.Provider) option {
	return func(cfg *cacheConfig) {
		if p != nil {
			cfg.clockProvider = p
		}
	}
}

func withStrategy(kind evict.StrategyKind) option {
	return func(cfg *cacheConfig) {
		if kind != "" {
			cfg.strategy = kind
		}
	}
}

func withMetricsCollector(col metrics.Collector) option {
	return func(cfg *cacheConfig) {
		if col != nil {
			cfg.metricsCollector = col
		}
	}
}

func withMetricsEnabled(enabled bool) option {
	return func(cfg *cacheConfig) {
		cfg.enableMetrics = enabled
	}
}

func withStrictMode(strict bool) option {
	return func(cfg *cacheConfig) {
		cfg.strictMode = strict
	}
}

func withShardCount(shards int) option {
	return func(cfg *cacheConfig) {
		if shards > 0 {
			cfg.shardCount = shards
		}
	}
}

func withCleanupInterval(interval time.Duration) option {
	return func(cfg *cacheConfig) {
		cfg.cleanupInterval = interval
	}
}

func withMaxMemoryBytes(limit int64) option {
	return func(cfg *cacheConfig) {
		cfg.maxMemoryBytes = limit
	}
}

func withName(name string) option {
	return func(cfg *cacheConfig) {
		if name != "" {
			cfg.name = name
		}
	}
}

// validate checks cacheConfig invariants before constructing the underlying
// storage engine. In non-strict mode, negative capacities and TTLs are
// normalized to zero (unbounded / non-expiring).
func (cfg *cacheConfig) validate() error {
	if cfg == nil {
		return wrapError("validate", errInvalidConfig)
	}
	if cfg.clockProvider == nil {
		return wrapError("validate", errNilClockProvider)
	}
	if cfg.enableMetrics && cfg.metricsCollector == nil {
		return wrapError("validate", errNilMetricsCollector)
	}
	if cfg.strictMode {
		if cfg.maxEntries < 0 {
			return wrapError("validate", errNegativeCapacity)
		}
		if cfg.defaultTTL < 0 {
			return wrapError("validate", errNegativeTTL)
		}
	} else {
		if cfg.maxEntries < 0 {
			cfg.maxEntries = 0
		}
		if cfg.defaultTTL < 0 {
			cfg.defaultTTL = 0
		}
	}
	switch cfg.strategy {
	case evict.StrategyLRU, evict.StrategyFIFO:
	default:
		return wrapError("validate", fmt.Errorf("%w: %q", errUnsupportedStrategy, cfg.strategy))
	}
	if cfg.shardCount <= 0 {
		cfg.shardCount = 1
	}
	return nil
}

# Engineering

When rules conflict, the higher one wins:

    1 verifiable      every behavior proven by an automated e2e/integration
                      test; every dependency failure injectable
    2 correct
    3 fast by design  structures and budgets chosen before code,
                      benchmarks prove them
    4 simple          smallest design that meets 1-3

## 1. Design for verification

| Rule | How |
|---|---|
| Pure core, I/O at the edges | logic takes values, returns values/events; adapters own sockets, disks, clocks |
| Strongest proof first | formal proof where it fits (TLA+ for protocols and state machines, Lean for algorithms and invariants), executable specs (Cucumber) for behavior, then prod replay, then e2e/integration/behavioral tests; unit tests only for edge cases and security fuzzing |
| Enforce by machine | a rule a machine can check lives in a type, lint or CI rule, never in a comment, doc or AGENTS.md line; removing an anti-pattern ships the lint that blocks its return |
| No comments | survivors only: license headers, tool/compiler/DI/codegen directives (`//go:generate`, `@inject`, lint pragmas), public API doc comments, external constraints from a dependency, platform or protocol we cannot change (with issue/RFC link); a surprise in our own code gets a rename, type or redesign (`/no-comments`) |
| Inject every nondeterminism | clock, rng, ids, network, storage behind small interfaces; timers and timeouts run on event time |
| Lint determinism | ban wall clock, rng, random ids and hash-order iteration in anything reaching output or checkpoints; iterate sorted ids |
| Real dependencies in tests | testcontainers for every db, queue, object store and coordinator; fake only third parties |
| Fault hooks on every dependency | toxiproxy latency/drop/reset, kill -9, disk full, partition, slow consumer, clock skew |
| Assert behavior | a test must fail if the code under test returns zero values; diff full values, never counts or key membership; an empty comparison is red |
| Fail loud | every check, recon and job exits non-zero on mismatch or error; read the verdict, not the exit code; each error-level event ships with its alert |
| Two-phase formats | release N reads a new wire or checkpoint format, N+1 writes it; golden tests load N ↔ N+1 both ways; an unknown version fails fast, never loads empty |
| Generative tests | property tests + fuzzing on codecs, parsers, state machines |
| Benchmarks are tests | committed, budget-asserted, compared to main with benchstat; budgets only ratchet down |
| Observable by default | raw histograms (the TSDB computes p50/p99/p999), allocs, queue depth, bytes per entity; traces spans on the request path to attribute latency per hop |

Replay production. Where prod inputs are journaled (§8) and reachable,
every change touching state or the hot path replays them before merge:

    record    journal every external input at the edge, in the order the
              core consumed it: requests, feeds, config, time
    restore   checkpoint N-1 + the journal window after it
    run       baseline and candidate on the same inputs, event-time clock
    control   baseline vs itself diffs zero, else the harness is broken
    oracle    outputs keyed by input id, compared field by field;
              invariants (conservation, zero-sum balances) every round
    skew      the same diff across CPU arch and runtime versions
    gate      PR: pinned rounds on a local lab box, ≤ 5 min; nightly: full day
    sandbox   prod data stays in a no-egress, read-only box; only counts
              and field names leave

Shadow only the read path, fed from the archive tail: mirrored live writes
diverge on the first reordered input.

## 2. Budget first (designer writes it, before code)

    path          p99   throughput  allocs/op  memory  access pattern
    order.match   5µs   1M/s        0          64MB    point + range by price

    entity        bytes active  bytes idle
    account       4KB           ≤ 300B

    cost          $/month at target throughput, computed from resources

    faults        dependency × failure → expected behavior
    pg            conn reset mid-txn   → retry once, then reject, no partial write

Capacity curve: ramp load from 0 past peak per deployment shape; record
throughput, p99 and $ per step, and name the limiter. Every figure states
measured, computed or estimated, with date, place and rate.

## 3. Data structures (pick by access pattern)

| Access pattern | Use |
|---|---|
| dense integer keys | array index |
| point lookup | open-addressing hash map (swiss table), sharded by key under concurrency |
| ordered, range scans | B-tree with cache-line nodes; skip list when concurrent |
| min/max, scheduling | binary heap; timers on a hierarchical timing wheel |
| thread handoff 1→1 | SPSC ring buffer |
| N→1, N→M | MPSC / MPMC ring buffer |
| multi-stage pipeline | LMAX disruptor: one ring, sequence barriers |
| membership, dense | bitset, roaring bitmap |
| membership, sparse | bloom or cuckoo filter in front of the real lookup |
| counts, cardinality | count-min sketch, HyperLogLog |
| read-mostly shared state | copy-on-write snapshot, swapped atomically |
| flags, small enums | bitfields |

Every hot-path op is O(1) or O(log n), with capacity bounded by the budget.

## 4. Memory

- Stack over heap. Check escapes: `go build -gcflags=-m`.
- Hot path: 0 heap allocs, so throughput/latency is optimized and GC never
  pauses. Pools, free lists, per-batch arenas and recycled buffers, sized
  from the budget; a background memory manager pre-grows and pre-touches a 
  pool when it crosses a fill threshold, off the hot path.
- Dependencies on the hot path pass the same alloc benchmark. One that
  allocates inside is replaced by our own implementation.
- Zero-copy: slice views, flyweight decoders, mmap, sendfile/splice.
- Layout: SoA for scans, AoS for per-entity access. Hot fields share one
  64B line. Fields written by different threads padded to 128B.
- Per-entity state is lazy: an idle entity costs ~0. No eager per-entity
  maps, rings or boxed collections.
- Grow with load, never reserve the peak: a fixed upfront ceiling is either
  paid idle or crashes under load. Self-sizing runtimes over hand-tuned flags.

## 5. Concurrency

- One writer per piece of state. Pass ownership through queues.
- Shard by key first. Sharded locks where sharing is unavoidable.
- Pipelines: stage threads over bounded rings, natural batching,
  backpressure upstream.
- Atomics for counters, flags, sequences: acquire on read, release on
  publish, seq_cst only when proven necessary, fences around publication.
- Lock, atomic or lock-free: chosen by the contention in the budget.
- Latency-critical threads: pinned cores, NUMA-local memory, busy-spin.
- Go: fixed worker pools over ring buffers; no goroutine or channel per
  message on the hot path.

## 6. Compute & I/O

- Stream through short fixed buffers. Memory stays bounded by the buffer
  size, whatever the input size.
- Hot path makes 0 roundtrips: co-locate, cache in process, batch and pipeline the rest.
- Batch syscalls (io_uring, epoll, vectored I/O). The hot loop never
  calls syscalls, logs or allocates.
- SIMD over arrays; GPU for bulk parallel math.
- Predictable branches: sorted data, branchless selects, hot/cold split, PGO.
- Prices and money: fixed-point integers.
- Jobs are short and bounded. A value cheap to compute on read is computed on read.
- Bytes over paid links (NAT, cross-AZ, internet) are compressed - binary formatted.

## 7. Wire

| Use | Format |
|---|---|
| hot path, internal | SBE: fixed layout, zero-copy decode |
| service contracts | Protobuf |
| humans, third parties | JSON, at the edge |

## 8. Journal, cache, history

Default shape for every stateful service:

    ╭───────────────────╮
    │ input queue       │    every external input, journaled in consumed order
    ╰─────────┬─────────╯
              ▼
    ╭───────────────────╮    checkpoint periodically; restart =
    │ core, in memory   │    checkpoint + journal replay
    ╰─────────┬─────────╯
              ▼
    ╭───────────────────╮
    │ output queue      │    every effect, keyed by input id
    ╰─────────┬─────────╯
              ▼            each fed on its own
    db · object store · downstream queues · peer caches

    source       the journal; its replay is test oracle (§1), bench load,
                 recovery path
    fan-out      each downstream reads the output queue directly; never
                 A → B → C
    history      append-only versions and events; state is a projection;
                 retention tiers (memory → db → object store) in one config
    checkpoint   write, then rename; carries a reader version (§1)
    cache        in process: bounded, TTL, W-TinyLFU or LRU, invalidated by
                 event (messages, versioned keys); no remote cache tier
    persist      only what must survive a restart or replay; ephemeral
                 shared state (counters, presence) goes by gossip

| Concept | Need | Use |
|---|---|---|
| queue | internal, low latency, sequenced or replicated | Aeron: IPC/UDP; Cluster when a consensus sequencer is needed, Archive when persisted |
| queue | ephemeral fan-out between peers | Aeron multicast or gossip, no broker |
| queue | large-scale persisted distribution; consumers outside our binary protocols | Kafka |
| queue | small work queue beside the db | PostgreSQL `SKIP LOCKED` |
| db | history, config, locks, notify | PostgreSQL: advisory locks, LISTEN/NOTIFY |
| db | large scale | ScyllaDB |
| coordination | leases, leader election, strong consistency | etcd |
| object store | cold history, checkpoints, journal archive | S3-compatible: compressed, partitioned by time |
| cache | anything | in process; Redis and Valkey are banned |

Database discipline:

| Rule | How |
|---|---|
| Each query has its access path | PG: btree default, hash for equality, BRIN for append-only time order, GIN for jsonb/arrays/search, partial and `INCLUDE` for index-only scans; Scylla: one table per query, partition key from the access pattern |
| Each new or changed query ships its plan | PG `EXPLAIN (ANALYZE, BUFFERS)`; Scylla tracing; no full scan on a hot table |
| Retention drops whole partitions | PG time partitions, detach then drop; Scylla time-window compaction; object store date prefixes + lifecycle rule; never row-by-row deletes |
| Writes stay cheap | PG: updated columns stay unindexed (HOT), fillfactor 70-90 on update-heavy tables; Scylla: no read-before-write, no tombstone-heavy patterns |
| Bulk goes in batches | PG `COPY`; Scylla unlogged batch per partition; object store multipart |
| Reads are bounded | keyset pagination, never `OFFSET`; every query carries a limit and a timeout |
| Connections are pooled | pgbouncer + prepared statements; Scylla shard-aware driver |

## 9. Languages & code

Go by default. Zig for the hottest paths and native libraries.

- Reuse existing repo code (extract into a shared package if needed) or vetted
  dependencies before hand-rolling.
- Subtract before adding: delete dead code and legacy callers in the same wave;
  no backward-compat shims.
- Domain names (no `utils`, `helpers`, `manager`); errors carry context and
  propagate to the edge.

## 10. Gates (verifier blocks merge on any ✗)

    behavior  e2e + integration red→green; screenshots/video read back
    replay    where journaled: prod replay diffs zero, control run clean,
              invariants hold
    faults    every fault-matrix row passes
    perf      within budget; benchstat vs main shows no regression;
              allocs/op and bytes per entity in budget; no full scan on hot
              tables; write-path ratios hold (PG HOT ratio)
    cost      $/month at target throughput within budget
    simple    KISS, minimal diff, works standalone end to end; a better
              design replaces the old with no off-switch, rollback is the
              previous image
    lint      every anti-pattern the change removes has a lint blocking it
    scope     matches the brief; everything else filed as a follow-up
    leaks     no secrets or local-only detail in diff, PR text or media

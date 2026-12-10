package swarm

// Usage is what a member's session has spent so far, read from its transcripts: the main session
// and the subagents it ran.
type Usage struct {
	Input      int64   `json:"input"`       // uncached input tokens
	Output     int64   `json:"output"`      // output tokens
	CacheRead  int64   `json:"cache_read"`  // input tokens served from cache
	CacheWrite int64   `json:"cache_write"` // input tokens written to cache
	USD        float64 `json:"usd"`
	Calls      int     `json:"calls"` // billed model requests
	Model      string  `json:"model,omitempty"`
}

// Tokens is what the session paid full price for: everything but cache reads.
func (u Usage) Tokens() int64 { return u.Input + u.Output + u.CacheWrite }

// Meter reads a member's usage by its harness and session id. ok is false when the session has no
// transcript this process can find.
type Meter func(harness, session string) (u Usage, ok bool)

package wheel

// Wheel is a hierarchical timing wheel driven by an explicit event-time clock.
type Wheel struct{}

// New returns a timing wheel whose event-time clock starts at start.
func New(start uint64) *Wheel {
	return &Wheel{}
}

// Schedule schedules timer id to fire at event time at.
// If id is already pending, its deadline is updated to at.
func (w *Wheel) Schedule(at, id uint64) {}

// Cancel removes pending timer id and reports whether it was present.
func (w *Wheel) Cancel(id uint64) bool {
	return false
}

// Advance moves the clock to to (no-op if to < now) and invokes fire for every
// pending timer with deadline <= to in non-decreasing deadline order.
func (w *Wheel) Advance(to uint64, fire func(id uint64)) {}

// Len returns the number of currently pending timers.
func (w *Wheel) Len() int {
	return 0
}

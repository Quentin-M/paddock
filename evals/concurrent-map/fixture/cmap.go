package cmap

// Map is a concurrent hash map from uint64 keys to uint64 values.
type Map struct{}

// New returns a new Map sized using capacityHint as an initial capacity hint.
func New(capacityHint int) *Map {
	return &Map{}
}

// Get returns the value stored for k and true, or (0, false) if absent.
func (m *Map) Get(k uint64) (uint64, bool) {
	return 0, false
}

// Put stores v under key k, overwriting any existing value.
func (m *Map) Put(k, v uint64) {}

// Delete removes key k and reports whether it was present.
func (m *Map) Delete(k uint64) bool {
	return false
}

// Len returns the number of entries currently stored in the map.
func (m *Map) Len() int {
	return 0
}

package wheel

import "math/bits"

const (
	wheelBits  = 6
	wheelSlots = 1 << wheelBits
	wheelMask  = wheelSlots - 1
	numLevels  = 11
	dueLevel   = -1
	none       = int32(-1)
)

type slotList struct {
	head int32
	tail int32
}

type level struct {
	mask  uint64
	slots [wheelSlots]slotList
}

type node struct {
	at    uint64
	id    uint64
	prev  int32
	next  int32
	level int8
	slot  uint8
}

// Wheel is a hierarchical timing wheel driven by an explicit event-time clock.
type Wheel struct {
	now    uint64
	levels [numLevels]level
	due    slotList
	nodes  []node
	free   int32
	byID   map[uint64]int32
}

// New returns a timing wheel whose event-time clock starts at start.
func New(start uint64) *Wheel {
	w := &Wheel{
		now:  start,
		due:  slotList{head: none, tail: none},
		free: none,
		byID: make(map[uint64]int32),
	}
	for l := range w.levels {
		for s := range w.levels[l].slots {
			w.levels[l].slots[s] = slotList{head: none, tail: none}
		}
	}
	return w
}

// Schedule schedules timer id to fire at event time at.
// If id is already pending, its deadline is updated to at.
func (w *Wheel) Schedule(at, id uint64) {
	if idx, ok := w.byID[id]; ok {
		w.unlink(idx)
		w.nodes[idx].at = at
		w.insertNode(idx)
		return
	}
	idx := w.allocNode()
	w.nodes[idx] = node{
		at:   at,
		id:   id,
		prev: none,
		next: none,
	}
	w.byID[id] = idx
	w.insertNode(idx)
}

// Cancel removes pending timer id and reports whether it was present.
func (w *Wheel) Cancel(id uint64) bool {
	idx, ok := w.byID[id]
	if !ok {
		return false
	}
	delete(w.byID, id)
	w.unlink(idx)
	w.freeNode(idx)
	return true
}

// Advance moves the clock to to (no-op if to < now) and invokes fire for every
// pending timer with deadline <= to in non-decreasing deadline order.
func (w *Wheel) Advance(to uint64, fire func(id uint64)) {
	if to < w.now {
		return
	}
	for {
		w.drainDue(fire)

		if m := w.levels[0].mask; m != 0 {
			s := uint64(bits.TrailingZeros64(m))
			t := (w.now &^ wheelMask) | s
			if t > to {
				w.now = to
				return
			}
			w.now = t
			w.fireSlot(0, uint8(s), fire)
			continue
		}

		lvl := -1
		for l := 1; l < numLevels; l++ {
			if w.levels[l].mask != 0 {
				lvl = l
				break
			}
		}
		if lvl < 0 {
			w.now = to
			return
		}

		s := uint64(bits.TrailingZeros64(w.levels[lvl].mask))
		shift := uint(lvl * wheelBits)
		blockStart := (((w.now >> shift) &^ wheelMask) | s) << shift
		if blockStart > to {
			w.now = to
			return
		}

		w.now = blockStart
		w.cascade(lvl, uint8(s))
	}
}

// Len returns the number of currently pending timers.
func (w *Wheel) Len() int {
	return len(w.byID)
}

func (w *Wheel) allocNode() int32 {
	if w.free != none {
		idx := w.free
		w.free = w.nodes[idx].next
		return idx
	}
	idx := int32(len(w.nodes))
	w.nodes = append(w.nodes, node{})
	return idx
}

func (w *Wheel) freeNode(idx int32) {
	w.nodes[idx].next = w.free
	w.free = idx
}

func (w *Wheel) insertNode(idx int32) {
	at := w.nodes[idx].at
	if at <= w.now {
		w.nodes[idx].level = dueLevel
		w.nodes[idx].slot = 0
		w.pushBack(&w.due, idx)
		return
	}
	msb := 63 - bits.LeadingZeros64(at^w.now)
	lvl := msb / wheelBits
	s := uint8((at >> uint(lvl*wheelBits)) & wheelMask)
	w.nodes[idx].level = int8(lvl)
	w.nodes[idx].slot = s
	w.pushBack(&w.levels[lvl].slots[s], idx)
	w.levels[lvl].mask |= 1 << s
}

func (w *Wheel) pushBack(list *slotList, idx int32) {
	n := &w.nodes[idx]
	n.prev = list.tail
	n.next = none
	if list.tail != none {
		w.nodes[list.tail].next = idx
	} else {
		list.head = idx
	}
	list.tail = idx
}

func (w *Wheel) unlink(idx int32) {
	n := &w.nodes[idx]
	var list *slotList
	if n.level == dueLevel {
		list = &w.due
	} else {
		list = &w.levels[n.level].slots[n.slot]
	}

	if n.prev != none {
		w.nodes[n.prev].next = n.next
	} else {
		list.head = n.next
	}
	if n.next != none {
		w.nodes[n.next].prev = n.prev
	} else {
		list.tail = n.prev
	}
	if list.head == none && n.level != dueLevel {
		w.levels[n.level].mask &^= 1 << n.slot
	}
	n.prev = none
	n.next = none
}

func (w *Wheel) drainDue(fire func(id uint64)) {
	for w.due.head != none {
		idx := w.due.head
		id := w.nodes[idx].id
		w.unlink(idx)
		delete(w.byID, id)
		w.freeNode(idx)
		fire(id)
	}
}

func (w *Wheel) fireSlot(lvl int, s uint8, fire func(id uint64)) {
	list := &w.levels[lvl].slots[s]
	for list.head != none {
		idx := list.head
		id := w.nodes[idx].id
		w.unlink(idx)
		delete(w.byID, id)
		w.freeNode(idx)
		fire(id)
	}
}

func (w *Wheel) cascade(lvl int, s uint8) {
	list := &w.levels[lvl].slots[s]
	head := list.head
	list.head = none
	list.tail = none
	w.levels[lvl].mask &^= 1 << s

	for idx := head; idx != none; {
		next := w.nodes[idx].next
		w.nodes[idx].prev = none
		w.nodes[idx].next = none
		w.insertNode(idx)
		idx = next
	}
}

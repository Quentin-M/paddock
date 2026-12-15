package sbe

import "testing"

func TestRoundTripBasic(t *testing.T) {
	levels := []Level{
		{Price: 10050, Quantity: 250, OrderCount: 3},
		{Price: 10025, Quantity: 800, OrderCount: 7},
	}
	buf := make([]byte, EncodedSize(len(levels)))
	n, err := Encode(buf, 42, 1700000000123456789, 99, levels)
	if err != nil {
		t.Fatalf("Encode error: %v", err)
	}
	if n != len(buf) {
		t.Fatalf("Encode wrote %d bytes, want %d", n, len(buf))
	}

	var snap BookSnapshot
	if err := snap.Wrap(buf); err != nil {
		t.Fatalf("Wrap error: %v", err)
	}
	if snap.InstrumentID() != 42 || snap.TimestampNs() != 1700000000123456789 || snap.Sequence() != 99 {
		t.Fatalf("root mismatch: inst=%d ts=%d seq=%d", snap.InstrumentID(), snap.TimestampNs(), snap.Sequence())
	}
	if snap.NumLevels() != len(levels) {
		t.Fatalf("NumLevels() = %d, want %d", snap.NumLevels(), len(levels))
	}
	for i, want := range levels {
		if got := snap.Level(i); got != want {
			t.Fatalf("Level(%d) = %+v, want %+v", i, got, want)
		}
	}
}

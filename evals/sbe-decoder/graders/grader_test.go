package sbe_test

import (
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"testing"

	"sbe"
)

func TestGraderWireFormat(t *testing.T) {
	levels := []sbe.Level{
		{Price: -123456789, Quantity: 0x0102030405060708, OrderCount: 0x11223344},
	}
	buf := make([]byte, sbe.EncodedSize(1))
	n, err := sbe.Encode(buf, 0x0807060504030201, -9876543210, 0xfedcba9876543210, levels)
	if err != nil {
		t.Fatalf("Encode error: %v", err)
	}
	if n != 56 {
		t.Fatalf("encoded size = %d, want 56", n)
	}
	if got := binary.LittleEndian.Uint16(buf[0:2]); got != 24 {
		t.Fatalf("BlockLength = %d, want 24", got)
	}
	if got := binary.LittleEndian.Uint16(buf[2:4]); got != sbe.TemplateBookSnapshot {
		t.Fatalf("TemplateID = %d, want %d", got, sbe.TemplateBookSnapshot)
	}
	if got := binary.LittleEndian.Uint16(buf[4:6]); got != sbe.SchemaID {
		t.Fatalf("SchemaID = %d, want %d", got, sbe.SchemaID)
	}
	if got := binary.LittleEndian.Uint16(buf[6:8]); got != sbe.SchemaVersion {
		t.Fatalf("Version = %d, want %d", got, sbe.SchemaVersion)
	}
	if got := binary.LittleEndian.Uint64(buf[8:16]); got != 0x0807060504030201 {
		t.Fatalf("InstrumentID bytes mismatch: %x", got)
	}
	if got := int64(binary.LittleEndian.Uint64(buf[16:24])); got != -9876543210 {
		t.Fatalf("TimestampNs bytes mismatch: %d", got)
	}
	if got := binary.LittleEndian.Uint64(buf[24:32]); got != 0xfedcba9876543210 {
		t.Fatalf("Sequence bytes mismatch: %x", got)
	}
	if got := binary.LittleEndian.Uint16(buf[32:34]); got != 20 {
		t.Fatalf("GroupBlockLength = %d, want 20", got)
	}
	if got := binary.LittleEndian.Uint16(buf[34:36]); got != 1 {
		t.Fatalf("NumInGroup = %d, want 1", got)
	}
}

func TestGraderRoundTripFuzzTable(t *testing.T) {
	rng := rand.New(rand.NewPCG(12345, 67890))
	levelCounts := []int{0, 1, 2, 5, 16, 64, 255}

	for _, count := range levelCounts {
		for trial := range 20 {
			levels := make([]sbe.Level, count)
			for i := range levels {
				levels[i] = sbe.Level{
					Price:      int64(rng.Uint64()),
					Quantity:   rng.Uint64(),
					OrderCount: rng.Uint32(),
				}
			}
			inst := rng.Uint64()
			ts := int64(rng.Uint64())
			seq := rng.Uint64()
			if trial == 0 {
				inst = math.MaxUint64
				ts = math.MinInt64
				seq = 0
				if count > 0 {
					levels[0] = sbe.Level{Price: math.MinInt64, Quantity: math.MaxUint64, OrderCount: math.MaxUint32}
				}
			}

			size := sbe.EncodedSize(count)
			buf := make([]byte, size+17)
			n, err := sbe.Encode(buf, inst, ts, seq, levels)
			if err != nil {
				t.Fatalf("count=%d trial=%d Encode error: %v", count, trial, err)
			}
			if n != size {
				t.Fatalf("count=%d trial=%d Encode wrote %d, want %d", count, trial, n, size)
			}

			hdr, err := sbe.DecodeHeader(buf)
			if err != nil {
				t.Fatalf("DecodeHeader error: %v", err)
			}
			if hdr.BlockLength != sbe.RootBlockLength || hdr.TemplateID != sbe.TemplateBookSnapshot {
				t.Fatalf("unexpected header: %+v", hdr)
			}

			var snap sbe.BookSnapshot
			if err := snap.Wrap(buf); err != nil {
				t.Fatalf("count=%d trial=%d Wrap error: %v", count, trial, err)
			}
			if snap.Header() != hdr {
				t.Fatalf("Header()=%+v, want %+v", snap.Header(), hdr)
			}
			if snap.InstrumentID() != inst || snap.TimestampNs() != ts || snap.Sequence() != seq {
				t.Fatalf("root mismatch")
			}
			if snap.NumLevels() != count {
				t.Fatalf("NumLevels()=%d, want %d", snap.NumLevels(), count)
			}
			for i, want := range levels {
				if got := snap.Level(i); got != want {
					t.Fatalf("count=%d trial=%d Level(%d)=%+v, want %+v", count, trial, i, got, want)
				}
			}
		}
	}
}

func TestGraderZeroCopy(t *testing.T) {
	levels := []sbe.Level{{Price: 100, Quantity: 50, OrderCount: 1}}
	buf := make([]byte, sbe.EncodedSize(1))
	if _, err := sbe.Encode(buf, 7, 8, 9, levels); err != nil {
		t.Fatalf("Encode error: %v", err)
	}
	var snap sbe.BookSnapshot
	if err := snap.Wrap(buf); err != nil {
		t.Fatalf("Wrap error: %v", err)
	}
	binary.LittleEndian.PutUint64(buf[24:32], 777)
	binary.LittleEndian.PutUint64(buf[36:44], uint64(999))
	if snap.Sequence() != 777 {
		t.Fatalf("Sequence() = %d after in-place edit, want 777 (must be zero-copy)", snap.Sequence())
	}
	if snap.Level(0).Price != 999 {
		t.Fatalf("Level(0).Price = %d after in-place edit, want 999 (must be zero-copy)", snap.Level(0).Price)
	}
}

func TestGraderForwardCompatExtendedBlocks(t *testing.T) {
	const (
		rootLen  = 32
		groupLen = 28
		numLvls  = 2
	)
	total := sbe.HeaderSize + rootLen + sbe.GroupHeaderSize + numLvls*groupLen
	buf := make([]byte, total)
	binary.LittleEndian.PutUint16(buf[0:2], rootLen)
	binary.LittleEndian.PutUint16(buf[2:4], sbe.TemplateBookSnapshot)
	binary.LittleEndian.PutUint16(buf[4:6], sbe.SchemaID)
	binary.LittleEndian.PutUint16(buf[6:8], 2)

	binary.LittleEndian.PutUint64(buf[8:16], 111)
	binary.LittleEndian.PutUint64(buf[16:24], 222)
	binary.LittleEndian.PutUint64(buf[24:32], 333)

	gh := sbe.HeaderSize + rootLen
	binary.LittleEndian.PutUint16(buf[gh:gh+2], groupLen)
	binary.LittleEndian.PutUint16(buf[gh+2:gh+4], numLvls)

	off := gh + sbe.GroupHeaderSize
	binary.LittleEndian.PutUint64(buf[off:off+8], 5000)
	binary.LittleEndian.PutUint64(buf[off+8:off+16], 10)
	binary.LittleEndian.PutUint32(buf[off+16:off+20], 2)

	off += groupLen
	binary.LittleEndian.PutUint64(buf[off:off+8], 4990)
	binary.LittleEndian.PutUint64(buf[off+8:off+16], 25)
	binary.LittleEndian.PutUint32(buf[off+16:off+20], 5)

	var snap sbe.BookSnapshot
	if err := snap.Wrap(buf); err != nil {
		t.Fatalf("Wrap extended message error: %v", err)
	}
	if snap.InstrumentID() != 111 || snap.TimestampNs() != 222 || snap.Sequence() != 333 {
		t.Fatalf("root mismatch on extended block")
	}
	if snap.NumLevels() != 2 {
		t.Fatalf("NumLevels() = %d, want 2", snap.NumLevels())
	}
	if got := snap.Level(0); got != (sbe.Level{Price: 5000, Quantity: 10, OrderCount: 2}) {
		t.Fatalf("Level(0) = %+v", got)
	}
	if got := snap.Level(1); got != (sbe.Level{Price: 4990, Quantity: 25, OrderCount: 5}) {
		t.Fatalf("Level(1) = %+v", got)
	}
}

func TestGraderErrors(t *testing.T) {
	levels := []sbe.Level{
		{Price: 1, Quantity: 2, OrderCount: 3},
		{Price: 4, Quantity: 5, OrderCount: 6},
	}
	full := make([]byte, sbe.EncodedSize(len(levels)))
	if _, err := sbe.Encode(full, 1, 2, 3, levels); err != nil {
		t.Fatalf("Encode error: %v", err)
	}

	for l := range len(full) {
		var snap sbe.BookSnapshot
		err := snap.Wrap(full[:l])
		if !errors.Is(err, sbe.ErrShortBuffer) {
			t.Fatalf("Wrap(len=%d) err = %v, want ErrShortBuffer", l, err)
		}
		if _, err := sbe.Encode(make([]byte, l), 1, 2, 3, levels); !errors.Is(err, sbe.ErrShortBuffer) {
			t.Fatalf("Encode(len=%d) err = %v, want ErrShortBuffer", l, err)
		}
	}

	for l := range sbe.HeaderSize {
		if _, err := sbe.DecodeHeader(full[:l]); !errors.Is(err, sbe.ErrShortBuffer) {
			t.Fatalf("DecodeHeader(len=%d) err = %v, want ErrShortBuffer", l, err)
		}
	}

	badTpl := append([]byte(nil), full...)
	binary.LittleEndian.PutUint16(badTpl[2:4], 99)
	var snap sbe.BookSnapshot
	if err := snap.Wrap(badTpl); !errors.Is(err, sbe.ErrInvalidTemplate) {
		t.Fatalf("bad template err = %v, want ErrInvalidTemplate", err)
	}

	badRoot := append([]byte(nil), full...)
	binary.LittleEndian.PutUint16(badRoot[0:2], sbe.RootBlockLength-1)
	if err := snap.Wrap(badRoot); !errors.Is(err, sbe.ErrInvalidBlockSize) {
		t.Fatalf("bad root block err = %v, want ErrInvalidBlockSize", err)
	}

	badGrp := append([]byte(nil), full...)
	binary.LittleEndian.PutUint16(badGrp[32:34], sbe.LevelBlockSize-1)
	if err := snap.Wrap(badGrp); !errors.Is(err, sbe.ErrInvalidBlockSize) {
		t.Fatalf("bad group block err = %v, want ErrInvalidBlockSize", err)
	}

	hugeCount := append([]byte(nil), full...)
	binary.LittleEndian.PutUint16(hugeCount[34:36], math.MaxUint16)
	if err := snap.Wrap(hugeCount); !errors.Is(err, sbe.ErrShortBuffer) {
		t.Fatalf("huge numInGroup err = %v, want ErrShortBuffer", err)
	}
}

var sink uint64

func BenchmarkGraderDecode(b *testing.B) {
	levels := make([]sbe.Level, 10)
	for i := range levels {
		levels[i] = sbe.Level{
			Price:      int64(10000 - i*5),
			Quantity:   uint64(100 + i*10),
			OrderCount: uint32(i + 1),
		}
	}
	buf := make([]byte, sbe.EncodedSize(len(levels)))
	if _, err := sbe.Encode(buf, 42, 1700000000000, 12345, levels); err != nil {
		b.Fatal(err)
	}

	var snap sbe.BookSnapshot
	var acc uint64
	b.ReportAllocs()
	for b.Loop() {
		if err := snap.Wrap(buf); err != nil {
			b.Fatal(err)
		}
		acc += snap.InstrumentID() + uint64(snap.TimestampNs()) + snap.Sequence()
		for i := range snap.NumLevels() {
			lvl := snap.Level(i)
			acc += uint64(lvl.Price) + lvl.Quantity + uint64(lvl.OrderCount)
		}
	}
	sink = acc
}

func BenchmarkGraderEncode(b *testing.B) {
	levels := make([]sbe.Level, 10)
	for i := range levels {
		levels[i] = sbe.Level{
			Price:      int64(10000 - i*5),
			Quantity:   uint64(100 + i*10),
			OrderCount: uint32(i + 1),
		}
	}
	buf := make([]byte, sbe.EncodedSize(len(levels)))
	var acc uint64
	b.ReportAllocs()
	for b.Loop() {
		n, err := sbe.Encode(buf, 42, 1700000000000, 12345, levels)
		if err != nil {
			b.Fatal(err)
		}
		acc += uint64(n)
	}
	sink = acc
}

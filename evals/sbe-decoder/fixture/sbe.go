package sbe

import "errors"

const (
	HeaderSize      = 8
	RootBlockLength = 24
	GroupHeaderSize = 4
	LevelBlockSize  = 20

	TemplateBookSnapshot uint16 = 1
	SchemaID             uint16 = 1
	SchemaVersion        uint16 = 1
)

var (
	ErrShortBuffer      = errors.New("sbe: buffer too short")
	ErrInvalidTemplate  = errors.New("sbe: invalid template id")
	ErrInvalidBlockSize = errors.New("sbe: block length too small")
	ErrTooManyLevels    = errors.New("sbe: level count exceeds uint16")
)

// Header is the 8-byte little-endian SBE message header.
type Header struct {
	BlockLength uint16
	TemplateID  uint16
	SchemaID    uint16
	Version     uint16
}

// Level is a single price-level entry in the repeating group.
type Level struct {
	Price      int64
	Quantity   uint64
	OrderCount uint32
}

// BookSnapshot is a zero-copy flyweight decoder over an SBE BookSnapshot buffer.
type BookSnapshot struct {
	buf []byte
}

// DecodeHeader decodes the 8-byte SBE message header from buf.
func DecodeHeader(buf []byte) (Header, error) {
	return Header{}, ErrShortBuffer
}

// Wrap validates buf and binds the flyweight to it without copying or allocating.
func (s *BookSnapshot) Wrap(buf []byte) error {
	s.buf = buf
	return ErrShortBuffer
}

// Header returns the decoded message header.
func (s *BookSnapshot) Header() Header {
	return Header{}
}

// InstrumentID returns the instrument identifier from the root block.
func (s *BookSnapshot) InstrumentID() uint64 {
	return 0
}

// TimestampNs returns the nanosecond timestamp from the root block.
func (s *BookSnapshot) TimestampNs() int64 {
	return 0
}

// Sequence returns the sequence number from the root block.
func (s *BookSnapshot) Sequence() uint64 {
	return 0
}

// NumLevels returns the number of price levels in the repeating group.
func (s *BookSnapshot) NumLevels() int {
	return 0
}

// Level returns the i-th price level in the repeating group (0 <= i < NumLevels()).
func (s *BookSnapshot) Level(i int) Level {
	return Level{}
}

// EncodedSize returns the byte length required to encode a BookSnapshot with numLevels levels.
func EncodedSize(numLevels int) int {
	return 0
}

// Encode serializes a BookSnapshot into dst and returns the number of bytes written.
func Encode(dst []byte, instrumentID uint64, timestampNs int64, sequence uint64, levels []Level) (int, error) {
	return 0, ErrShortBuffer
}

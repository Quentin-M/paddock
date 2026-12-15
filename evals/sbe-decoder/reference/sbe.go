package sbe

import (
	"encoding/binary"
	"errors"
	"math"
)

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
	buf           []byte
	header        Header
	groupDataOff  int
	groupBlockLen int
	numLevels     int
}

// DecodeHeader decodes the 8-byte SBE message header from buf.
func DecodeHeader(buf []byte) (Header, error) {
	if len(buf) < HeaderSize {
		return Header{}, ErrShortBuffer
	}
	return Header{
		BlockLength: binary.LittleEndian.Uint16(buf[0:2]),
		TemplateID:  binary.LittleEndian.Uint16(buf[2:4]),
		SchemaID:    binary.LittleEndian.Uint16(buf[4:6]),
		Version:     binary.LittleEndian.Uint16(buf[6:8]),
	}, nil
}

// Wrap validates buf and binds the flyweight to it without copying or allocating.
func (s *BookSnapshot) Wrap(buf []byte) error {
	hdr, err := DecodeHeader(buf)
	if err != nil {
		return err
	}
	if hdr.TemplateID != TemplateBookSnapshot {
		return ErrInvalidTemplate
	}
	if hdr.BlockLength < RootBlockLength {
		return ErrInvalidBlockSize
	}

	groupHdrOff := HeaderSize + int(hdr.BlockLength)
	if len(buf) < groupHdrOff+GroupHeaderSize {
		return ErrShortBuffer
	}
	groupBlockLen := int(binary.LittleEndian.Uint16(buf[groupHdrOff : groupHdrOff+2]))
	numLevels := int(binary.LittleEndian.Uint16(buf[groupHdrOff+2 : groupHdrOff+4]))
	if groupBlockLen < LevelBlockSize {
		return ErrInvalidBlockSize
	}

	groupDataOff := groupHdrOff + GroupHeaderSize
	totalSize := int64(groupDataOff) + int64(numLevels)*int64(groupBlockLen)
	if int64(len(buf)) < totalSize {
		return ErrShortBuffer
	}

	s.buf = buf[:totalSize]
	s.header = hdr
	s.groupDataOff = groupDataOff
	s.groupBlockLen = groupBlockLen
	s.numLevels = numLevels
	return nil
}

// Header returns the decoded message header.
func (s *BookSnapshot) Header() Header {
	return s.header
}

// InstrumentID returns the instrument identifier from the root block.
func (s *BookSnapshot) InstrumentID() uint64 {
	return binary.LittleEndian.Uint64(s.buf[8:16])
}

// TimestampNs returns the nanosecond timestamp from the root block.
func (s *BookSnapshot) TimestampNs() int64 {
	return int64(binary.LittleEndian.Uint64(s.buf[16:24]))
}

// Sequence returns the sequence number from the root block.
func (s *BookSnapshot) Sequence() uint64 {
	return binary.LittleEndian.Uint64(s.buf[24:32])
}

// NumLevels returns the number of price levels in the repeating group.
func (s *BookSnapshot) NumLevels() int {
	return s.numLevels
}

// Level returns the i-th price level in the repeating group (0 <= i < NumLevels()).
func (s *BookSnapshot) Level(i int) Level {
	if i < 0 || i >= s.numLevels {
		panic("sbe: level index out of range")
	}
	off := s.groupDataOff + i*s.groupBlockLen
	b := s.buf[off : off+LevelBlockSize]
	return Level{
		Price:      int64(binary.LittleEndian.Uint64(b[0:8])),
		Quantity:   binary.LittleEndian.Uint64(b[8:16]),
		OrderCount: binary.LittleEndian.Uint32(b[16:20]),
	}
}

// EncodedSize returns the byte length required to encode a BookSnapshot with numLevels levels.
func EncodedSize(numLevels int) int {
	return HeaderSize + RootBlockLength + GroupHeaderSize + numLevels*LevelBlockSize
}

// Encode serializes a BookSnapshot into dst and returns the number of bytes written.
func Encode(dst []byte, instrumentID uint64, timestampNs int64, sequence uint64, levels []Level) (int, error) {
	if len(levels) > math.MaxUint16 {
		return 0, ErrTooManyLevels
	}
	size := EncodedSize(len(levels))
	if len(dst) < size {
		return 0, ErrShortBuffer
	}

	binary.LittleEndian.PutUint16(dst[0:2], RootBlockLength)
	binary.LittleEndian.PutUint16(dst[2:4], TemplateBookSnapshot)
	binary.LittleEndian.PutUint16(dst[4:6], SchemaID)
	binary.LittleEndian.PutUint16(dst[6:8], SchemaVersion)

	binary.LittleEndian.PutUint64(dst[8:16], instrumentID)
	binary.LittleEndian.PutUint64(dst[16:24], uint64(timestampNs))
	binary.LittleEndian.PutUint64(dst[24:32], sequence)

	const groupHdrOff = HeaderSize + RootBlockLength
	binary.LittleEndian.PutUint16(dst[groupHdrOff:groupHdrOff+2], LevelBlockSize)
	binary.LittleEndian.PutUint16(dst[groupHdrOff+2:groupHdrOff+4], uint16(len(levels)))

	off := groupHdrOff + GroupHeaderSize
	for _, lvl := range levels {
		b := dst[off : off+LevelBlockSize]
		binary.LittleEndian.PutUint64(b[0:8], uint64(lvl.Price))
		binary.LittleEndian.PutUint64(b[8:16], lvl.Quantity)
		binary.LittleEndian.PutUint32(b[16:20], lvl.OrderCount)
		off += LevelBlockSize
	}
	return size, nil
}

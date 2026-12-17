package hc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Framed protocol constants matching herdr-core (hc) v0.1.23+.
const (
	// HeaderSize is the 9-byte binary frame header:
	// [0:4] channel (uint32 LE), [4] kind (uint8), [5:9] length (uint32 LE).
	HeaderSize = 9

	// MaxFrame caps a single binary frame payload to guard memory.
	MaxFrame = 16 << 20

	// Frame kinds.
	KindData           uint8 = 0 // channel 0: JSON-RPC 2.0; channel > 0: VT bytes or event JSON lines
	KindCredit         uint8 = 1 // client -> server: 4-byte uint32 LE byte grant
	KindClose          uint8 = 2 // client -> server: empty; server -> client: optional UTF-8 reason
	KindResize         uint8 = 3 // 4-byte [cols: uint16 LE][rows: uint16 LE]
	KindFocus          uint8 = 4 // 1-byte [0 or 1]
	KindFacts          uint8 = 5 // JSON object payload
	KindAutomaticInput uint8 = 6 // automatic terminal reply bytes
)

// ErrFrameTooLarge is returned when a frame length exceeds MaxFrame.
var ErrFrameTooLarge = errors.New("hc: frame exceeds max size")

// Frame is one multiplexed message on a framed herdr-core connection.
type Frame struct {
	Channel uint32
	Kind    uint8
	Payload []byte
}

// WriteFrame encodes and writes one 9-byte header + payload frame to w.
func WriteFrame(w io.Writer, f Frame) error {
	if len(f.Payload) > MaxFrame {
		return fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, len(f.Payload), MaxFrame)
	}
	buf := make([]byte, HeaderSize+len(f.Payload))
	binary.LittleEndian.PutUint32(buf[0:4], f.Channel)
	buf[4] = f.Kind
	binary.LittleEndian.PutUint32(buf[5:9], uint32(len(f.Payload)))
	copy(buf[HeaderSize:], f.Payload)
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one framed message from r.
func ReadFrame(r io.Reader) (Frame, error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	ch := binary.LittleEndian.Uint32(hdr[0:4])
	kind := hdr[4]
	n := binary.LittleEndian.Uint32(hdr[5:9])
	if n > MaxFrame {
		return Frame{}, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, n, MaxFrame)
	}
	var payload []byte
	if n > 0 {
		payload = make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return Frame{}, err
		}
	}
	return Frame{Channel: ch, Kind: kind, Payload: payload}, nil
}

// EncodeCredit encodes a 4-byte little-endian flow-control credit grant.
func EncodeCredit(n uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, n)
	return b
}

// DecodeCredit decodes a 4-byte little-endian credit payload.
func DecodeCredit(b []byte) (uint32, bool) {
	if len(b) < 4 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b[:4]), true
}

// EncodeResize encodes [cols: uint16 LE][rows: uint16 LE].
func EncodeResize(cols, rows uint16) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint16(b[0:2], cols)
	binary.LittleEndian.PutUint16(b[2:4], rows)
	return b
}

// DecodeResize decodes [cols: uint16 LE][rows: uint16 LE].
func DecodeResize(b []byte) (cols, rows uint16, ok bool) {
	if len(b) < 4 {
		return 0, 0, false
	}
	return binary.LittleEndian.Uint16(b[0:2]), binary.LittleEndian.Uint16(b[2:4]), true
}

// EncodeFocus encodes a 1-byte focus boolean (1 focused, 0 unfocused).
func EncodeFocus(focused bool) []byte {
	if focused {
		return []byte{1}
	}
	return []byte{0}
}

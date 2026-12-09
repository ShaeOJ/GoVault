package sv2

import (
	"encoding/binary"
	"fmt"
	"math"
)

// Primitive SV2 wire types (see the spec's "Data Types" section): all
// fixed-width integers are little-endian; variable-length fields carry an
// explicit length prefix sized to their max (U8 for *0_255, U16 for *0_64K).
// U256 is a raw 32-byte string, passed through unchanged — this package never
// interprets it as a number, only compares/copies bytes.
//
// Ported from asicpool's internal/stratum/sv2/types.go (the pool side of
// this same protocol) — GoVault and asicpool are separate Go modules with no
// shared library, so this is a deliberate duplication, not drift: both sides
// implement the same spec independently, same as how two different SV2
// projects (e.g. SRI and a from-scratch Go pool) would never share code.

type writer struct {
	buf []byte
}

func newWriter() *writer { return &writer{buf: make([]byte, 0, 128)} }

func (w *writer) Bytes() []byte { return w.buf }

func (w *writer) U8(v uint8)    { w.buf = append(w.buf, v) }
func (w *writer) Bool(v bool)   { w.U8(boolByte(v)) }
func (w *writer) U16(v uint16)  { w.buf = binary.LittleEndian.AppendUint16(w.buf, v) }
func (w *writer) U24(v uint32) {
	w.buf = append(w.buf, byte(v), byte(v>>8), byte(v>>16))
}
func (w *writer) U32(v uint32)  { w.buf = binary.LittleEndian.AppendUint32(w.buf, v) }
func (w *writer) U64(v uint64)  { w.buf = binary.LittleEndian.AppendUint64(w.buf, v) }
func (w *writer) F32(v float32) { w.U32(math.Float32bits(v)) }

func (w *writer) U256(v []byte) error {
	if len(v) > 32 {
		return fmt.Errorf("sv2: U256 value too long (%d bytes)", len(v))
	}
	var b [32]byte
	copy(b[:], v)
	w.buf = append(w.buf, b[:]...)
	return nil
}

func (w *writer) Str0_255(s string) error {
	if len(s) > 255 {
		return fmt.Errorf("sv2: STR0_255 too long (%d bytes)", len(s))
	}
	w.U8(uint8(len(s)))
	w.buf = append(w.buf, s...)
	return nil
}

func (w *writer) B0_32(b []byte) error {
	if len(b) > 32 {
		return fmt.Errorf("sv2: B0_32 too long (%d bytes)", len(b))
	}
	w.U8(uint8(len(b)))
	w.buf = append(w.buf, b...)
	return nil
}

func (w *writer) B0_64K(b []byte) error {
	if len(b) > 0xFFFF {
		return fmt.Errorf("sv2: B0_64K too long (%d bytes)", len(b))
	}
	w.U16(uint16(len(b)))
	w.buf = append(w.buf, b...)
	return nil
}

func (w *writer) B0_255(b []byte) error {
	if len(b) > 255 {
		return fmt.Errorf("sv2: B0_255 too long (%d bytes)", len(b))
	}
	w.U8(uint8(len(b)))
	w.buf = append(w.buf, b...)
	return nil
}

func (w *writer) B0_16M(b []byte) error {
	if len(b) > 0xFFFFFF {
		return fmt.Errorf("sv2: B0_16M too long (%d bytes)", len(b))
	}
	w.U24(uint32(len(b)))
	w.buf = append(w.buf, b...)
	return nil
}

// SeqU256 writes SEQ0_255[U256]: a 1-byte count then that many 32-byte entries.
func (w *writer) SeqU256(items [][]byte) error {
	if len(items) > 255 {
		return fmt.Errorf("sv2: SEQ0_255 too many items (%d)", len(items))
	}
	w.U8(uint8(len(items)))
	for _, it := range items {
		if err := w.U256(it); err != nil {
			return err
		}
	}
	return nil
}

// SeqU256_64K writes SEQ0_64K[U256]: a 2-byte count then that many 32-byte entries.
func (w *writer) SeqU256_64K(items [][]byte) error {
	if len(items) > 0xFFFF {
		return fmt.Errorf("sv2: SEQ0_64K too many items (%d)", len(items))
	}
	w.U16(uint16(len(items)))
	for _, it := range items {
		if err := w.U256(it); err != nil {
			return err
		}
	}
	return nil
}

func (w *writer) SeqU16(items []uint16) error {
	if len(items) > 0xFFFF {
		return fmt.Errorf("sv2: SEQ0_64K too many items (%d)", len(items))
	}
	w.U16(uint16(len(items)))
	for _, it := range items {
		w.U16(it)
	}
	return nil
}

func (w *writer) SeqB0_16M(items [][]byte) error {
	if len(items) > 0xFFFF {
		return fmt.Errorf("sv2: SEQ0_64K too many items (%d)", len(items))
	}
	w.U16(uint16(len(items)))
	for _, it := range items {
		if err := w.B0_16M(it); err != nil {
			return err
		}
	}
	return nil
}

// OptionU32 writes OPTION[U32]: a 1-byte presence flag, then the U32 if present.
func (w *writer) OptionU32(v *uint32) {
	if v == nil {
		w.U8(0)
		return
	}
	w.U8(1)
	w.U32(*v)
}

func boolByte(v bool) uint8 {
	if v {
		return 1
	}
	return 0
}

// reader walks a decoded frame payload. Every method returns an error on a
// short read instead of panicking — payloads come straight off the wire.
type reader struct {
	buf []byte
	pos int
}

func newReader(b []byte) *reader { return &reader{buf: b} }

func (r *reader) need(n int) error {
	if r.pos+n > len(r.buf) {
		return fmt.Errorf("sv2: short read: need %d bytes at offset %d, have %d total", n, r.pos, len(r.buf))
	}
	return nil
}

func (r *reader) U8() (uint8, error) {
	if err := r.need(1); err != nil {
		return 0, err
	}
	v := r.buf[r.pos]
	r.pos++
	return v, nil
}

func (r *reader) Bool() (bool, error) {
	v, err := r.U8()
	return v != 0, err
}

func (r *reader) U16() (uint16, error) {
	if err := r.need(2); err != nil {
		return 0, err
	}
	v := binary.LittleEndian.Uint16(r.buf[r.pos:])
	r.pos += 2
	return v, nil
}

func (r *reader) U24() (uint32, error) {
	if err := r.need(3); err != nil {
		return 0, err
	}
	v := uint32(r.buf[r.pos]) | uint32(r.buf[r.pos+1])<<8 | uint32(r.buf[r.pos+2])<<16
	r.pos += 3
	return v, nil
}

func (r *reader) U32() (uint32, error) {
	if err := r.need(4); err != nil {
		return 0, err
	}
	v := binary.LittleEndian.Uint32(r.buf[r.pos:])
	r.pos += 4
	return v, nil
}

func (r *reader) U64() (uint64, error) {
	if err := r.need(8); err != nil {
		return 0, err
	}
	v := binary.LittleEndian.Uint64(r.buf[r.pos:])
	r.pos += 8
	return v, nil
}

func (r *reader) F32() (float32, error) {
	v, err := r.U32()
	return math.Float32frombits(v), err
}

func (r *reader) U256() ([]byte, error) {
	if err := r.need(32); err != nil {
		return nil, err
	}
	v := make([]byte, 32)
	copy(v, r.buf[r.pos:r.pos+32])
	r.pos += 32
	return v, nil
}

func (r *reader) Str0_255() (string, error) {
	n, err := r.U8()
	if err != nil {
		return "", err
	}
	if err := r.need(int(n)); err != nil {
		return "", err
	}
	s := string(r.buf[r.pos : r.pos+int(n)])
	r.pos += int(n)
	return s, nil
}

func (r *reader) B0_32() ([]byte, error) {
	n, err := r.U8()
	if err != nil {
		return nil, err
	}
	if err := r.need(int(n)); err != nil {
		return nil, err
	}
	b := make([]byte, n)
	copy(b, r.buf[r.pos:r.pos+int(n)])
	r.pos += int(n)
	return b, nil
}

func (r *reader) B0_64K() ([]byte, error) {
	n, err := r.U16()
	if err != nil {
		return nil, err
	}
	if err := r.need(int(n)); err != nil {
		return nil, err
	}
	b := make([]byte, n)
	copy(b, r.buf[r.pos:r.pos+int(n)])
	r.pos += int(n)
	return b, nil
}

func (r *reader) B0_255() ([]byte, error) {
	n, err := r.U8()
	if err != nil {
		return nil, err
	}
	if err := r.need(int(n)); err != nil {
		return nil, err
	}
	b := make([]byte, n)
	copy(b, r.buf[r.pos:r.pos+int(n)])
	r.pos += int(n)
	return b, nil
}

func (r *reader) B0_16M() ([]byte, error) {
	n, err := r.U24()
	if err != nil {
		return nil, err
	}
	if err := r.need(int(n)); err != nil {
		return nil, err
	}
	b := make([]byte, n)
	copy(b, r.buf[r.pos:r.pos+int(n)])
	r.pos += int(n)
	return b, nil
}

func (r *reader) SeqU256() ([][]byte, error) {
	n, err := r.U8()
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, n)
	for i := 0; i < int(n); i++ {
		v, err := r.U256()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (r *reader) SeqU256_64K() ([][]byte, error) {
	n, err := r.U16()
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, n)
	for i := 0; i < int(n); i++ {
		v, err := r.U256()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (r *reader) SeqU16() ([]uint16, error) {
	n, err := r.U16()
	if err != nil {
		return nil, err
	}
	out := make([]uint16, 0, n)
	for i := 0; i < int(n); i++ {
		v, err := r.U16()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (r *reader) SeqB0_16M() ([][]byte, error) {
	n, err := r.U16()
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, n)
	for i := 0; i < int(n); i++ {
		v, err := r.B0_16M()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (r *reader) OptionU32() (*uint32, error) {
	present, err := r.U8()
	if err != nil {
		return nil, err
	}
	if present == 0 {
		return nil, nil
	}
	v, err := r.U32()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// Done reports whether every byte of the payload was consumed.
func (r *reader) Done() bool { return r.pos == len(r.buf) }

func checkDone(r *reader, name string) error {
	if !r.Done() {
		return fmt.Errorf("sv2: %s: %d trailing bytes", name, len(r.buf)-r.pos)
	}
	return nil
}

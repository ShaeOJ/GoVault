package sv2

import (
	"fmt"
	"io"
)

// This file implements spec 4.6 "Encrypted stratum message framing": once
// the Noise handshake (noise.go) completes, every Frame (frame.go) is
// wrapped in this AEAD envelope before hitting the wire. Transport is the
// one object client code talks to after the handshake returns — it never
// sees raw Noise cipherstate directly.

const (
	maxCiphertextBlock = 65535
	macLen             = 16
	maxPlaintextBlock  = maxCiphertextBlock - macLen // 65519
)

// Transport is a handshake-established, bidirectional encrypted SV2 session.
// send encrypts what we write (c1, initiator->responder — this package only
// ever plays the initiator); recv decrypts what we read (c2).
type Transport struct {
	rw   io.ReadWriter
	recv cipherState
	send cipherState
}

func (t *Transport) WriteFrame(f *Frame) error {
	var hdr [frameHeaderLen]byte
	ext := f.ExtensionType &^ 0x8000
	if f.ChannelMsg {
		ext |= 0x8000
	}
	hdr[0] = byte(ext)
	hdr[1] = byte(ext >> 8)
	hdr[2] = f.MsgType
	l := uint32(len(f.Payload))
	hdr[3] = byte(l)
	hdr[4] = byte(l >> 8)
	hdr[5] = byte(l >> 16)

	encHdr, err := t.send.encryptWithAd(nil, hdr[:])
	if err != nil {
		return fmt.Errorf("sv2: encrypt frame header: %w", err)
	}
	if _, err := t.rw.Write(encHdr); err != nil {
		return fmt.Errorf("sv2: write encrypted header: %w", err)
	}

	payload := f.Payload
	for len(payload) > 0 {
		n := len(payload)
		if n > maxPlaintextBlock {
			n = maxPlaintextBlock
		}
		block, err := t.send.encryptWithAd(nil, payload[:n])
		if err != nil {
			return fmt.Errorf("sv2: encrypt frame payload block: %w", err)
		}
		if _, err := t.rw.Write(block); err != nil {
			return fmt.Errorf("sv2: write encrypted payload block: %w", err)
		}
		payload = payload[n:]
	}
	return nil
}

func (t *Transport) ReadFrame() (*Frame, error) {
	var encHdr [frameHeaderLen + macLen]byte
	if _, err := io.ReadFull(t.rw, encHdr[:]); err != nil {
		return nil, fmt.Errorf("sv2: read encrypted header: %w", err)
	}
	hdr, err := t.recv.decryptWithAd(nil, encHdr[:])
	if err != nil {
		return nil, fmt.Errorf("sv2: decrypt frame header: %w", err)
	}
	extAndFlag := uint16(hdr[0]) | uint16(hdr[1])<<8
	msgType := hdr[2]
	plainLen := uint32(hdr[3]) | uint32(hdr[4])<<8 | uint32(hdr[5])<<16

	payload := make([]byte, 0, plainLen)
	remaining := plainLen
	for remaining > 0 {
		n := remaining
		if n > maxPlaintextBlock {
			n = maxPlaintextBlock
		}
		ctLen := n + macLen
		ct := make([]byte, ctLen)
		if _, err := io.ReadFull(t.rw, ct); err != nil {
			return nil, fmt.Errorf("sv2: read encrypted payload block: %w", err)
		}
		pt, err := t.recv.decryptWithAd(nil, ct)
		if err != nil {
			return nil, fmt.Errorf("sv2: decrypt frame payload block: %w", err)
		}
		payload = append(payload, pt...)
		remaining -= n
	}

	return &Frame{
		ExtensionType: extAndFlag &^ 0x8000,
		ChannelMsg:    extAndFlag&0x8000 != 0,
		MsgType:       msgType,
		Payload:       payload,
	}, nil
}

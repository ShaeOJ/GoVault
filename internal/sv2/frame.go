// Package sv2 implements the miner/client side of Stratum V2: Mining
// Protocol (Extended Channel) and Job Declaration Protocol, enough to let
// GoVault act as a Job Declaration Client (JDC) against a pool like
// asicpool's "SV2 Sovereign" feature — see that project's
// docs/SV2_JOB_DECLARATION.md for the full design and staging. This package
// is the client counterpart of asicpool's internal/stratum/sv2 (the pool/
// server side of the exact same protocol); the two can't share code (separate
// Go modules, and asicpool's package is internal/ so it's not importable
// anyway) so this is an independent implementation against the same spec
// (github.com/stratum-mining/sv2-spec), not a port with drift risk baked in.
package sv2

import (
	"encoding/binary"
	"fmt"
	"io"
)

// Message type IDs (Mining Protocol), per the SV2 spec's message-types table.
const (
	MsgSetupConnection        = 0x00
	MsgSetupConnectionSuccess = 0x01
	MsgSetupConnectionError   = 0x02

	MsgOpenExtendedMiningChannel        = 0x13
	MsgOpenExtendedMiningChannelSuccess = 0x14
	MsgOpenMiningChannelError           = 0x15

	MsgUpdateChannel      = 0x16
	MsgUpdateChannelError = 0x17

	MsgSubmitSharesExtended = 0x1b
	MsgSubmitSharesSuccess  = 0x1c
	MsgSubmitSharesError    = 0x1d

	MsgNewExtendedMiningJob = 0x1f

	MsgSetNewPrevHash = 0x20
	MsgSetTarget      = 0x21

	MsgSetCustomMiningJob        = 0x22
	MsgSetCustomMiningJobSuccess = 0x23
	MsgSetCustomMiningJobError   = 0x24
)

// Message type IDs (Job Declaration Protocol). None of these set the
// channel_msg bit — JD connections have no concept of a mining channel.
const (
	MsgAllocateMiningJobToken        = 0x50
	MsgAllocateMiningJobTokenSuccess = 0x51

	MsgProvideMissingTransactions        = 0x55
	MsgProvideMissingTransactionsSuccess = 0x56

	MsgDeclareMiningJob        = 0x57
	MsgDeclareMiningJobSuccess = 0x58
	MsgDeclareMiningJobError   = 0x59

	MsgPushSolution = 0x60
)

// Protocol identifies which SV2 sub-protocol a connection is for.
const (
	ProtocolMining         = 0
	ProtocolJobDeclaration = 1
)

const frameHeaderLen = 6

// Frame is one decoded SV2 message: header fields plus the still-encoded
// payload (decoded by the caller once it knows MsgType).
type Frame struct {
	ExtensionType uint16 // low 15 bits; bit 15 is the channel_msg flag
	ChannelMsg    bool
	MsgType       uint8
	Payload       []byte
}

// ReadFrame reads one SV2 frame from r — the plaintext stream produced by
// the Noise transport (see noise.go/transport.go).
func ReadFrame(r io.Reader) (*Frame, error) {
	var hdr [frameHeaderLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, fmt.Errorf("sv2: read frame header: %w", err)
	}
	extAndFlag := binary.LittleEndian.Uint16(hdr[0:2])
	msgType := hdr[2]
	length := uint32(hdr[3]) | uint32(hdr[4])<<8 | uint32(hdr[5])<<16

	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, fmt.Errorf("sv2: read frame payload (len %d): %w", length, err)
		}
	}
	return &Frame{
		ExtensionType: extAndFlag &^ 0x8000,
		ChannelMsg:    extAndFlag&0x8000 != 0,
		MsgType:       msgType,
		Payload:       payload,
	}, nil
}

// WriteFrame writes one SV2 frame to w (plaintext — the Noise transport
// encrypts it before it hits the wire).
func WriteFrame(w io.Writer, f *Frame) error {
	if len(f.Payload) > 0xFFFFFF {
		return fmt.Errorf("sv2: payload too large (%d bytes, max %d)", len(f.Payload), 0xFFFFFF)
	}
	var hdr [frameHeaderLen]byte
	ext := f.ExtensionType &^ 0x8000
	if f.ChannelMsg {
		ext |= 0x8000
	}
	binary.LittleEndian.PutUint16(hdr[0:2], ext)
	hdr[2] = f.MsgType
	l := uint32(len(f.Payload))
	hdr[3] = byte(l)
	hdr[4] = byte(l >> 8)
	hdr[5] = byte(l >> 16)
	if _, err := w.Write(hdr[:]); err != nil {
		return fmt.Errorf("sv2: write frame header: %w", err)
	}
	if len(f.Payload) > 0 {
		if _, err := w.Write(f.Payload); err != nil {
			return fmt.Errorf("sv2: write frame payload: %w", err)
		}
	}
	return nil
}

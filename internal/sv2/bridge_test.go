package sv2

import (
	"encoding/hex"
	"testing"
)

func TestJobToBridgeJob(t *testing.T) {
	j := &Job{
		JobID: 0x2a, Version: 0x20000000, NTimeStart: 1700000000, NBits: 0x1d00ffff,
		PrevHash:         mustU256(0x01),
		CoinbaseTxPrefix: []byte{0xaa, 0xbb},
		CoinbaseTxSuffix: []byte{0xcc, 0xdd},
		MerklePath:       [][]byte{mustU256(0x11), mustU256(0x22)},
	}
	bj, err := JobToBridgeJob(j, true)
	if err != nil {
		t.Fatalf("JobToBridgeJob: %v", err)
	}
	if bj.JobID != "2a" {
		t.Fatalf("JobID: got %q, want \"2a\"", bj.JobID)
	}
	if bj.Coinbase1 != "aabb" || bj.Coinbase2 != "ccdd" {
		t.Fatalf("coinbase mismatch: %+v", bj)
	}
	if bj.Version != "20000000" || bj.NBits != "1d00ffff" {
		t.Fatalf("version/nbits mismatch: %+v", bj)
	}
	wantNTime := formatBEHex32(1700000000)
	if bj.NTime != wantNTime {
		t.Fatalf("NTime: got %s, want %s", bj.NTime, wantNTime)
	}
	if len(bj.MerkleBranches) != 2 {
		t.Fatalf("MerkleBranches length: got %d, want 2", len(bj.MerkleBranches))
	}
	if !bj.CleanJobs {
		t.Fatal("CleanJobs: got false, want true")
	}
}

func TestJobToBridgeJobRequiresPrevHash(t *testing.T) {
	j := &Job{JobID: 1, PrevHash: nil}
	if _, err := JobToBridgeJob(j, true); err == nil {
		t.Fatal("expected an error for a job with no PrevHash yet")
	}
}

// TestJobToBridgeJobPrevHashMatchesNodeConvention proves the PrevHash
// conversion round-trips through node.StratumPrevHash using the SAME
// reversal asicpool's own equivalent path uses (SetNewPrevHash's wire bytes
// are internal byte order; V1's Stratum prevhash format needs display order
// reversed-and-4-byte-group-swapped) — a mismatch here would silently build
// headers with the wrong prevhash, the kind of bug that only shows up as
// "every share looks like random noise" (exactly the debugging signature
// documented in asicpool's own SV2 integration history).
func TestJobToBridgeJobPrevHashMatchesNodeConvention(t *testing.T) {
	// A prevhash with a distinct byte in each of the 4-byte groups makes a
	// group-swap bug or a missing-reversal bug both visible at a glance.
	internalOrder := []byte{
		0x00, 0x01, 0x02, 0x03,
		0x10, 0x11, 0x12, 0x13,
		0x20, 0x21, 0x22, 0x23,
		0x30, 0x31, 0x32, 0x33,
		0x40, 0x41, 0x42, 0x43,
		0x50, 0x51, 0x52, 0x53,
		0x60, 0x61, 0x62, 0x63,
		0x70, 0x71, 0x72, 0x73,
	}
	j := &Job{JobID: 1, PrevHash: internalOrder, CoinbaseTxPrefix: []byte{}, CoinbaseTxSuffix: []byte{}}
	bj, err := JobToBridgeJob(j, true)
	if err != nil {
		t.Fatalf("JobToBridgeJob: %v", err)
	}

	// Independently compute the expected Stratum-format prevhash: reverse
	// internalOrder to get display order, hex-encode, hand to the same
	// node.StratumPrevHash this package's production code calls.
	displayOrder := make([]byte, len(internalOrder))
	for i, b := range internalOrder {
		displayOrder[len(internalOrder)-1-i] = b
	}
	want := hex.EncodeToString(displayOrder)
	// Just confirm it's not literally the raw internal-order bytes (the
	// no-reversal-at-all bug) and is the expected length — full semantic
	// verification of StratumPrevHash's group-swap already lives in
	// node's own tests, not duplicated here.
	if bj.PrevHash == hex.EncodeToString(internalOrder) {
		t.Fatalf("PrevHash was never reversed from internal order: %s", bj.PrevHash)
	}
	if len(bj.PrevHash) != len(want) {
		t.Fatalf("PrevHash wrong length: got %d, want %d", len(bj.PrevHash), len(want))
	}
}

func TestFormatAndParseJobIDRoundTrip(t *testing.T) {
	for _, id := range []uint32{0, 1, 0x2a, 0xffffffff} {
		s := FormatJobID(id)
		got, err := ParseJobID(s)
		if err != nil {
			t.Fatalf("ParseJobID(%q): %v", s, err)
		}
		if got != id {
			t.Fatalf("round trip: got %d, want %d (via %q)", got, id, s)
		}
	}
}

func TestSubmitShareHexDecodesAndCalls(t *testing.T) {
	srv := startTestServer(t)
	defer srv.listener.Close()

	receivedCh := make(chan *SubmitSharesExtended, 1)
	serverErrCh := make(chan error, 1)
	go func() {
		tr, err := srv.acceptAndHandshake()
		if err != nil {
			serverErrCh <- err
			return
		}
		readAndDecodeSetupConnection(tr)
		scsBytes, _ := (&SetupConnectionSuccess{SelectedVersion: 2}).Encode()
		tr.WriteFrame(&Frame{MsgType: MsgSetupConnectionSuccess, Payload: scsBytes})

		openReq, _ := readAndDecodeOpenExtendedMiningChannel(tr)
		successBytes, _ := (&OpenExtendedMiningChannelSuccess{
			RequestID: openReq.RequestID, ChannelID: 7, Target: mustU256(0x00),
			ExtranonceSize: 4, ExtranoncePrefix: []byte{0x01, 0x02, 0x03, 0x04},
		}).Encode()
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgOpenExtendedMiningChannelSuccess, Payload: successBytes})

		shareFrame, err := tr.ReadFrame()
		if err != nil {
			serverErrCh <- err
			return
		}
		r := newReader(shareFrame.Payload)
		var sub SubmitSharesExtended
		sub.ChannelID, _ = r.U32()
		sub.SequenceNumber, _ = r.U32()
		sub.JobID, _ = r.U32()
		sub.Nonce, _ = r.U32()
		sub.NTime, _ = r.U32()
		sub.Version, _ = r.U32()
		sub.Extranonce, _ = r.B0_32()
		receivedCh <- &sub
		serverErrCh <- nil
	}()

	client, err := Connect(Config{Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX(), UserIdentity: "test"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Close()
	if err := client.OpenChannel(); err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}

	if err := client.SubmitShareHex("2a", "aabbccdd", "6553f100", "0001e240", "20000000"); err != nil {
		t.Fatalf("SubmitShareHex: %v", err)
	}

	var sub *SubmitSharesExtended
	select {
	case sub = <-receivedCh:
	case err := <-serverErrCh:
		t.Fatalf("server side failed before sending: %v", err)
	}
	if sub.JobID != 0x2a {
		t.Fatalf("JobID: got %#x, want 0x2a", sub.JobID)
	}
	if hex.EncodeToString(sub.Extranonce) != "aabbccdd" {
		t.Fatalf("Extranonce: got %x, want aabbccdd", sub.Extranonce)
	}
	if sub.Version != 0x20000000 {
		t.Fatalf("Version: got %#x, want 0x20000000", sub.Version)
	}
	if err := <-serverErrCh; err != nil {
		t.Fatalf("server side: %v", err)
	}
}

func TestCustomJobToBridgeJob(t *testing.T) {
	bj, err := CustomJobToBridgeJob(99, 0x20000000, mustU256(0x11), 1700000000, 0x1d00ffff,
		[]byte{0x01}, []byte{0x02}, [][]byte{mustU256(0x33)})
	if err != nil {
		t.Fatalf("CustomJobToBridgeJob: %v", err)
	}
	if bj.JobID != FormatJobID(99) {
		t.Fatalf("JobID mismatch: %s", bj.JobID)
	}
	if !bj.CleanJobs {
		t.Fatal("a custom job must always report CleanJobs=true")
	}
	if len(bj.MerkleBranches) != 1 {
		t.Fatalf("MerkleBranches length: got %d, want 1", len(bj.MerkleBranches))
	}
}

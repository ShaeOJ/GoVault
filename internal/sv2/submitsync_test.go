package sv2

import (
	"testing"
	"time"
)

// TestSubmitShareSyncAccepted proves SubmitShareSync correlates the right
// response to the right submission by sequence number, and returns rather
// than relying only on the OnShareAccepted callback.
func TestSubmitShareSyncAccepted(t *testing.T) {
	srv := startTestServer(t)
	defer srv.listener.Close()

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
		var seq uint32
		r.U32() // channel_id
		seq, _ = r.U32()

		successShareBytes, _ := (&SubmitSharesSuccess{ChannelID: 7, LastSequenceNumber: seq, NewSubmitsAcceptedCount: 1, NewSharesSum: 500}).Encode()
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSubmitSharesSuccess, Payload: successShareBytes})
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
	go client.Run()

	accepted, reason, err := client.SubmitShareSync(42, []byte{0xaa, 0xbb, 0xcc, 0xdd}, 123, 456, 0x20000000, 2*time.Second)
	if err != nil {
		t.Fatalf("SubmitShareSync: %v", err)
	}
	if !accepted {
		t.Fatalf("got rejected (%q), want accepted", reason)
	}
	if err := <-serverErrCh; err != nil {
		t.Fatalf("server side: %v", err)
	}
}

// TestSubmitShareSyncRejected covers the other outcome, and proves a
// rejection reason round-trips through to the caller.
func TestSubmitShareSyncRejected(t *testing.T) {
	srv := startTestServer(t)
	defer srv.listener.Close()

	go func() {
		tr, err := srv.acceptAndHandshake()
		if err != nil {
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
			return
		}
		r := newReader(shareFrame.Payload)
		r.U32() // channel_id
		seq, _ := r.U32()

		errBytes, _ := (&SubmitSharesError{ChannelID: 7, SequenceNumber: seq, ErrorCode: "stale-job"}).encodeForSyncTest()
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSubmitSharesError, Payload: errBytes})
	}()

	client, err := Connect(Config{Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX(), UserIdentity: "test"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Close()
	if err := client.OpenChannel(); err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	go client.Run()

	accepted, reason, err := client.SubmitShareSync(42, []byte{0xaa, 0xbb, 0xcc, 0xdd}, 123, 456, 0x20000000, 2*time.Second)
	if err != nil {
		t.Fatalf("SubmitShareSync: %v", err)
	}
	if accepted {
		t.Fatal("got accepted, want rejected")
	}
	if reason != "stale-job" {
		t.Fatalf("reason: got %q, want stale-job", reason)
	}
}

func (m *SubmitSharesError) encodeForSyncTest() ([]byte, error) {
	w := newWriter()
	w.U32(m.ChannelID)
	w.U32(m.SequenceNumber)
	if err := w.Str0_255(m.ErrorCode); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

// TestSubmitShareHexSync proves the hex-string wrapper (the one
// stratum.Server's OnShareForward hook will actually call) correctly
// decodes and correlates too.
func TestSubmitShareHexSync(t *testing.T) {
	srv := startTestServer(t)
	defer srv.listener.Close()

	go func() {
		tr, err := srv.acceptAndHandshake()
		if err != nil {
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
			return
		}
		r := newReader(shareFrame.Payload)
		r.U32()
		seq, _ := r.U32()
		var jobID uint32
		jobID, _ = r.U32()
		if jobID != 0x2a {
			return
		}

		successShareBytes, _ := (&SubmitSharesSuccess{ChannelID: 7, LastSequenceNumber: seq, NewSubmitsAcceptedCount: 1, NewSharesSum: 16}).Encode()
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSubmitSharesSuccess, Payload: successShareBytes})
	}()

	client, err := Connect(Config{Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX(), UserIdentity: "test"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Close()
	if err := client.OpenChannel(); err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	go client.Run()

	accepted, _, err := client.SubmitShareHexSync("2a", "aabbccdd", "6553f100", "0001e240", "20000000", 2*time.Second)
	if err != nil {
		t.Fatalf("SubmitShareHexSync: %v", err)
	}
	if !accepted {
		t.Fatal("got rejected, want accepted")
	}
}

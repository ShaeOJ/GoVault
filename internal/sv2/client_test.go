package sv2

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"
)

// testServer drives just enough of the pool/responder role to exercise
// Client end to end over a real TCP socket — the server-side counterpart of
// noise_test.go's testResponder, extended with the Mining Protocol messages
// a real pool would send. Deliberately minimal (one channel, hand-fed
// responses) — this is a test double, not a second pool implementation.
type testServer struct {
	responder *testResponder
	listener  net.Listener
	tr        *Transport // set once a connection is accepted+handshaken

	mu        sync.Mutex
	channelID uint32
}

func startTestServer(t *testing.T) *testServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return &testServer{responder: newTestResponder(t), listener: l}
}

// acceptAndHandshake accepts one connection and completes the responder
// side of the handshake, storing the resulting Transport for the caller to
// drive the rest of the exchange on (from the SAME goroutine that calls
// this — tests below run the server side in its own goroutine throughout).
func (s *testServer) acceptAndHandshake() (*Transport, error) {
	conn, err := s.listener.Accept()
	if err != nil {
		return nil, err
	}
	return s.responder.handshake(conn)
}

func readAndDecodeSetupConnection(tr *Transport) (*SetupConnection, error) {
	frame, err := tr.ReadFrame()
	if err != nil {
		return nil, err
	}
	// This package has no DecodeSetupConnection (a client never receives
	// one) — decode by hand via the reader, same shape the real responder
	// decoder uses.
	r := newReader(frame.Payload)
	m := &SetupConnection{}
	m.Protocol, _ = r.U8()
	m.MinVersion, _ = r.U16()
	m.MaxVersion, _ = r.U16()
	m.Flags, _ = r.U32()
	m.EndpointHost, _ = r.Str0_255()
	m.EndpointPort, _ = r.U16()
	m.Vendor, _ = r.Str0_255()
	m.HardwareVersion, _ = r.Str0_255()
	m.Firmware, _ = r.Str0_255()
	m.DeviceID, _ = r.Str0_255()
	return m, nil
}

func readAndDecodeOpenExtendedMiningChannel(tr *Transport) (*OpenExtendedMiningChannel, error) {
	frame, err := tr.ReadFrame()
	if err != nil {
		return nil, err
	}
	r := newReader(frame.Payload)
	m := &OpenExtendedMiningChannel{}
	m.RequestID, _ = r.U32()
	m.UserIdentity, _ = r.Str0_255()
	m.NominalHashRate, _ = r.F32()
	m.MaxTarget, _ = r.U256()
	m.MinExtranonceSize, _ = r.U16()
	return m, nil
}

// TestClientConnectOpenChannelAndMineOneJob exercises the full happy path:
// connect, open a channel, receive an immediately-activating job, submit a
// share for it, and see the acceptance come back through OnShareAccepted.
func TestClientConnectOpenChannelAndMineOneJob(t *testing.T) {
	srv := startTestServer(t)
	defer srv.listener.Close()

	serverErrCh := make(chan error, 1)
	go func() {
		tr, err := srv.acceptAndHandshake()
		if err != nil {
			serverErrCh <- err
			return
		}

		if _, err := readAndDecodeSetupConnection(tr); err != nil {
			serverErrCh <- err
			return
		}
		scsBytes, _ := (&SetupConnectionSuccess{SelectedVersion: 2}).Encode()
		if err := tr.WriteFrame(&Frame{MsgType: MsgSetupConnectionSuccess, Payload: scsBytes}); err != nil {
			serverErrCh <- err
			return
		}

		openReq, err := readAndDecodeOpenExtendedMiningChannel(tr)
		if err != nil {
			serverErrCh <- err
			return
		}
		successBytes, _ := (&OpenExtendedMiningChannelSuccess{
			RequestID: openReq.RequestID, ChannelID: 7, Target: mustU256(0x00),
			ExtranonceSize: 4, ExtranoncePrefix: []byte{0xaa, 0xbb, 0xcc, 0xdd}, GroupChannelID: 0,
		}).Encode()
		if err := tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgOpenExtendedMiningChannelSuccess, Payload: successBytes}); err != nil {
			serverErrCh <- err
			return
		}

		// Establish a prevhash first (a real pool always has one by the
		// time it can usefully open a channel), THEN send an immediately-
		// activating job referencing it.
		prevHashBytes, _ := (&SetNewPrevHash{ChannelID: 7, JobID: 999, PrevHash: mustU256(0x11), NTimeStart: 1, NBits: 0x1d00ffff}).Encode()
		if err := tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSetNewPrevHash, Payload: prevHashBytes}); err != nil {
			serverErrCh <- err
			return
		}

		ntime := uint32(1700000000)
		jobBytes, _ := encodeTestJob(&NewExtendedMiningJob{
			ChannelID: 7, JobID: 42, NTimeStart: &ntime, Version: 0x20000000,
			VersionRollingAllowed: true, MerklePath: nil,
			CoinbaseTxPrefix: []byte{0x01}, CoinbaseTxSuffix: []byte{0x02},
		})
		if err := tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgNewExtendedMiningJob, Payload: jobBytes}); err != nil {
			serverErrCh <- err
			return
		}

		// Now read the share the client should submit for that job.
		shareFrame, err := tr.ReadFrame()
		if err != nil {
			serverErrCh <- err
			return
		}
		if shareFrame.MsgType != MsgSubmitSharesExtended {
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
		if sub.JobID != 42 {
			serverErrCh <- err
			return
		}

		successShareBytes, _ := (&SubmitSharesSuccess{ChannelID: 7, LastSequenceNumber: sub.SequenceNumber, NewSubmitsAcceptedCount: 1, NewSharesSum: 1000}).Encode()
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSubmitSharesSuccess, Payload: successShareBytes})
		serverErrCh <- nil
	}()

	client, err := Connect(Config{
		Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX(),
		UserIdentity: "bc1qtest.worker1", NominalHashRate: 1e12,
		Vendor: "govault", HardwareVersion: "jdc", Firmware: "v1", DeviceID: "test",
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Close()

	if err := client.OpenChannel(); err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	chanID, extranoncePrefix, extranonceSize := client.ChannelInfo()
	if chanID != 7 || extranonceSize != 4 {
		t.Fatalf("ChannelInfo mismatch: chanID=%d extranonceSize=%d", chanID, extranonceSize)
	}
	if len(extranoncePrefix) != 4 {
		t.Fatalf("ExtranoncePrefix: got %d bytes, want 4", len(extranoncePrefix))
	}

	jobReceived := make(chan *Job, 1)
	client.OnJob = func(j *Job) { jobReceived <- j }
	shareAccepted := make(chan struct{}, 1)
	client.OnShareAccepted = func(count uint32, sum uint64) { shareAccepted <- struct{}{} }

	runErrCh := make(chan error, 1)
	go func() { runErrCh <- client.Run() }()

	var job *Job
	select {
	case job = <-jobReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnJob")
	}
	if job.JobID != 42 || job.NTimeStart != 1700000000 {
		t.Fatalf("job mismatch: %+v", job)
	}
	if string(job.PrevHash) != string(mustU256(0x11)) {
		t.Fatalf("job.PrevHash not populated from the prior SetNewPrevHash")
	}

	if err := client.SubmitShare(job.JobID, []byte{0x01, 0x02, 0x03, 0x04}, 123456, job.NTimeStart, job.Version); err != nil {
		t.Fatalf("SubmitShare: %v", err)
	}

	select {
	case <-shareAccepted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnShareAccepted")
	}

	if err := <-serverErrCh; err != nil {
		t.Fatalf("server side: %v", err)
	}
}

// TestClientActivatesFutureJobViaSetNewPrevHash covers the OTHER activation
// path: NewExtendedMiningJob with NTimeStart ABSENT must sit pending until a
// SetNewPrevHash referencing its job_id arrives — it must NOT fire OnJob on
// its own.
func TestClientActivatesFutureJobViaSetNewPrevHash(t *testing.T) {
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

		// Future job: NTimeStart absent.
		jobBytes, _ := encodeTestJob(&NewExtendedMiningJob{
			ChannelID: 7, JobID: 55, NTimeStart: nil, Version: 0x20000000,
			CoinbaseTxPrefix: []byte{0x01}, CoinbaseTxSuffix: []byte{0x02},
		})
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgNewExtendedMiningJob, Payload: jobBytes})

		// Give the client a moment where, if it (incorrectly) activated the
		// future job immediately, OnJob would already have fired before
		// this SetNewPrevHash shows up.
		time.Sleep(50 * time.Millisecond)

		prevHashBytes, _ := (&SetNewPrevHash{ChannelID: 7, JobID: 55, PrevHash: mustU256(0x22), NTimeStart: 999, NBits: 0x1d00ffff}).Encode()
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSetNewPrevHash, Payload: prevHashBytes})
		serverErrCh <- nil
	}()

	client, err := Connect(Config{
		Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX(),
		UserIdentity: "bc1qtest.worker1", NominalHashRate: 1e12,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Close()
	if err := client.OpenChannel(); err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}

	jobReceived := make(chan *Job, 1)
	var activationCount int
	var mu sync.Mutex
	client.OnJob = func(j *Job) {
		mu.Lock()
		activationCount++
		mu.Unlock()
		jobReceived <- j
	}
	go client.Run()

	var job *Job
	select {
	case job = <-jobReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnJob (future job should still activate once SetNewPrevHash arrives)")
	}
	if job.JobID != 55 || job.NTimeStart != 999 {
		t.Fatalf("job mismatch: %+v", job)
	}
	mu.Lock()
	count := activationCount
	mu.Unlock()
	if count != 1 {
		t.Fatalf("OnJob fired %d times, want exactly 1 (must not fire before SetNewPrevHash)", count)
	}

	if err := <-serverErrCh; err != nil {
		t.Fatalf("server side: %v", err)
	}
}

// TestClientIgnoresPoolEchoOfActivatedCustomJob is a regression test for a
// real bug a live cross-check against asicpool's actual sv2.Server/JDServer
// found: the pool echoes a just-redeemed custom job back as a genuine
// NewExtendedMiningJob frame (ch.sendJob is the same call path a normal
// broadcast job uses), which — before customJobID/hasCustomJobID existed —
// made handleNewExtendedMiningJob build a SECOND Job from stale
// lastPrevHash/lastNBits (a custom job never goes through SetNewPrevHash,
// so that state was never populated for it) and silently clobber the
// correct one ActivateCustomJob had just installed, while also double-
// firing OnJob.
func TestClientIgnoresPoolEchoOfActivatedCustomJob(t *testing.T) {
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

		// Real server wire order (asicpool's handleSetCustomMiningJob):
		// SetCustomMiningJobSuccess first, then the job echoed as a genuine
		// NewExtendedMiningJob on the SAME connection — sent back to back,
		// deliberately with no delay between them, to exercise the actual
		// race the cross-check found rather than one slowed down enough to
		// hide it.
		if _, err := tr.ReadFrame(); err != nil { // the SetCustomMiningJob request itself
			serverErrCh <- err
			return
		}
		// RequestID is always 1 for this message — see Client.SetCustomMiningJob.
		// No Encode exists for this type (production code only decodes it,
		// since a real client never sends one) — build the 3xU32 wire
		// layout directly, same reasoning encodeTestJob's doc comment gives.
		w := newWriter()
		w.U32(7)  // ChannelID
		w.U32(1)  // RequestID
		w.U32(77) // JobID
		successBytes2 := w.Bytes()
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSetCustomMiningJobSuccess, Payload: successBytes2})

		// The pool's echo of the redeemed job: same JobID, NTimeStart
		// present (immediate activation, same as a real custom job), but
		// deliberately a DIFFERENT CoinbaseTxPrefix than what was really
		// declared — if this gets activated instead of being ignored, the
		// mismatch is how the test catches it.
		ntime := uint32(999)
		echoBytes, _ := encodeTestJob(&NewExtendedMiningJob{
			ChannelID: 7, JobID: 77, NTimeStart: &ntime, Version: 0x20000000,
			CoinbaseTxPrefix: []byte{0xEE, 0xEE}, CoinbaseTxSuffix: []byte{0xEE, 0xEE},
		})
		tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgNewExtendedMiningJob, Payload: echoBytes})
		time.Sleep(50 * time.Millisecond)
		serverErrCh <- nil
	}()

	client, err := Connect(Config{
		Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX(),
		UserIdentity: "bc1qtest.worker1", NominalHashRate: 1e12,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Close()
	if err := client.OpenChannel(); err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}

	var mu sync.Mutex
	var onJobCount int
	client.OnJob = func(j *Job) {
		mu.Lock()
		onJobCount++
		mu.Unlock()
	}
	go client.Run()

	jobID, err := client.SetCustomMiningJob(
		[]byte{0x01}, 0x20000000, bytes.Repeat([]byte{0xab}, 32), 123, 0x1d00ffff,
		2, []byte{0x50}, 0xffffffff, []byte{0x01, 0, 0, 0, 0, 0, 0, 0, 0, 0}, 0, nil,
	)
	if err != nil {
		t.Fatalf("SetCustomMiningJob: %v", err)
	}
	realJob := &Job{
		JobID: jobID, Version: 0x20000000, PrevHash: bytes.Repeat([]byte{0xab}, 32),
		NTimeStart: 123, NBits: 0x1d00ffff,
		CoinbaseTxPrefix: []byte{0x01}, CoinbaseTxSuffix: []byte{0x02},
	}
	client.ActivateCustomJob(realJob)

	if err := <-serverErrCh; err != nil {
		t.Fatalf("server side: %v", err)
	}
	time.Sleep(20 * time.Millisecond) // let the echo, if mishandled, finish propagating

	mu.Lock()
	count := onJobCount
	mu.Unlock()
	if count != 1 {
		t.Fatalf("OnJob fired %d times, want exactly 1 (the pool's echo of the custom job must be ignored)", count)
	}
	if got := client.CurrentJob(); got != realJob {
		t.Fatalf("CurrentJob() = %+v, want the real activated job unchanged (echo must not clobber it)", got)
	}
}

func TestClientActivateCustomJobUpdatesCurrentJobAndFiresOnJob(t *testing.T) {
	c := &Client{pendingJobs: map[uint32]*Job{99: {JobID: 99}}}

	var gotFromCallback *Job
	c.OnJob = func(j *Job) { gotFromCallback = j }

	customJob := &Job{
		JobID: 42, Version: 0x20000000, PrevHash: bytes.Repeat([]byte{0xab}, 32),
		NTimeStart: 123, NBits: 0x1d00ffff,
		CoinbaseTxPrefix: []byte{0x01}, CoinbaseTxSuffix: []byte{0x02},
	}
	c.ActivateCustomJob(customJob)

	if got := c.CurrentJob(); got != customJob {
		t.Fatalf("CurrentJob() = %+v, want the activated custom job", got)
	}
	if gotFromCallback != customJob {
		t.Fatalf("OnJob callback did not receive the activated custom job")
	}
	c.mu.Lock()
	pendingLeft := len(c.pendingJobs)
	lastPrevHash := c.lastPrevHash
	c.mu.Unlock()
	if pendingLeft != 0 {
		t.Fatalf("expected ActivateCustomJob to clear stale pending jobs, %d remain", pendingLeft)
	}
	if !bytes.Equal(lastPrevHash, customJob.PrevHash) {
		t.Fatalf("lastPrevHash not updated from the custom job")
	}
}

// encodeTestJob is a local Encode for NewExtendedMiningJob, which this
// package's own client code never sends (only decodes) — test-only, same
// reasoning as SetupConnectionSuccess.Encode in messages.go.
func encodeTestJob(m *NewExtendedMiningJob) ([]byte, error) {
	w := newWriter()
	w.U32(m.ChannelID)
	w.U32(m.JobID)
	w.OptionU32(m.NTimeStart)
	w.U32(m.Version)
	w.Bool(m.VersionRollingAllowed)
	if err := w.SeqU256(m.MerklePath); err != nil {
		return nil, err
	}
	if err := w.B0_64K(m.CoinbaseTxPrefix); err != nil {
		return nil, err
	}
	if err := w.B0_64K(m.CoinbaseTxSuffix); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

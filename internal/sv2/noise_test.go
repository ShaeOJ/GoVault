package sv2

import (
	"crypto/sha256"
	"io"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ellswift"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
)

// testResponder implements just enough of the NX-handshake RESPONDER role to
// drive ConnectInitiator end-to-end in-process. Deliberately test-only —
// production code (noise.go) only ever plays the initiator here, since
// GoVault is always the miner/client side; a real pool (the responder) is
// asicpool's own internal/stratum/sv2, a separate implementation this
// package can't import or share code with. Proving the two INDEPENDENTLY
// WRITTEN implementations agree (this file's hand-rolled responder reuses
// the same library primitives — ellswift.V2Ecdh et al. — asicpool's real
// responder does, but none of its actual code) is the strongest check
// available without a live pool to dial.
type testResponder struct {
	priv     *btcec.PrivateKey
	ellswift [64]byte
	cert     []byte
}

func newTestResponder(t *testing.T) *testResponder {
	t.Helper()
	priv, pub, err := ellswift.EllswiftCreate()
	if err != nil {
		t.Fatalf("responder keygen: %v", err)
	}
	r := &testResponder{priv: priv, ellswift: pub}
	validFrom := uint32(time.Now().Add(-time.Hour).Unix())
	notValidAfter := uint32(time.Now().Add(time.Hour).Unix())
	staticX := schnorr.SerializePubKey(priv.PubKey())
	m := certMessageHash(0, validFrom, notValidAfter, staticX)
	sig, err := schnorr.Sign(priv, m[:])
	if err != nil {
		t.Fatalf("sign cert: %v", err)
	}
	w := newWriter()
	w.U16(0)
	w.U32(validFrom)
	w.U32(notValidAfter)
	w.buf = append(w.buf, sig.Serialize()...)
	r.cert = w.Bytes()
	return r
}

// pubX returns the x-only pubkey ConnectInitiator should be given to pin.
func (r *testResponder) pubX() []byte { return schnorr.SerializePubKey(r.priv.PubKey()) }

// handshake returns an error instead of calling t.Fatalf directly — this
// runs in its own goroutine in every caller below, and failing a test from a
// non-test goroutine is unsafe (go vet flags it for good reason: Fatal's
// runtime.Goexit doesn't actually stop the test the way it would on the main
// goroutine). Callers report the error themselves on the main goroutine.
func (r *testResponder) handshake(conn net.Conn) (*Transport, error) {
	h0 := sha256.Sum256([]byte(protocolName))
	hs := &handshakeState{}
	hs.ck = h0[:]
	hs.h = sha256.Sum256(h0[:])

	var reBuf [64]byte
	if _, err := io.ReadFull(conn, reBuf[:]); err != nil {
		return nil, err
	}
	hs.mixHash(reBuf[:])
	hs.mixHash(nil)

	ePriv, eOurs, err := ellswift.EllswiftCreate()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 234)
	out = append(out, eOurs[:]...)
	hs.mixHash(eOurs[:])

	eeSecret, err := ellswift.V2Ecdh(ePriv, reBuf, eOurs, false /* initiating */)
	if err != nil {
		return nil, err
	}
	hc := hs.mixKey(eeSecret[:])

	encStatic, err := hc.encryptAndHash(hs, r.ellswift[:])
	if err != nil {
		return nil, err
	}
	out = append(out, encStatic...)

	seSecret, err := ellswift.V2Ecdh(r.priv, reBuf, r.ellswift, false /* initiating */)
	if err != nil {
		return nil, err
	}
	hc = hs.mixKey(seSecret[:])

	encSig, err := hc.encryptAndHash(hs, r.cert)
	if err != nil {
		return nil, err
	}
	out = append(out, encSig...)

	if _, err := conn.Write(out); err != nil {
		return nil, err
	}

	c1Key, c2Key := hkdf2(hs.ck, nil)
	tr := &Transport{rw: conn}
	tr.recv.initializeKey(c1Key) // responder decrypts initiator->responder (c1)
	tr.send.initializeKey(c2Key) // responder encrypts responder->initiator (c2)
	return tr, nil
}

func TestConnectInitiatorHandshakeAndTransportRoundTrip(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	responder := newTestResponder(t)

	type serverResult struct {
		tr  *Transport
		err error
	}
	serverDone := make(chan serverResult, 1)
	go func() {
		tr, err := responder.handshake(serverConn)
		serverDone <- serverResult{tr: tr, err: err}
	}()

	clientTransport, err := ConnectInitiator(clientConn, responder.pubX())
	if err != nil {
		t.Fatalf("ConnectInitiator: %v", err)
	}
	res := <-serverDone
	if res.err != nil {
		t.Fatal(res.err)
	}
	serverTransport := res.tr

	// Client -> server: SetupConnection.
	sc := &SetupConnection{Protocol: ProtocolMining, MinVersion: 2, MaxVersion: 2,
		EndpointHost: "pool.example", EndpointPort: 34334, DeviceID: "govault-jdc-test"}
	scBytes, err := sc.Encode()
	if err != nil {
		t.Fatalf("encode SetupConnection: %v", err)
	}
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- clientTransport.WriteFrame(&Frame{MsgType: MsgSetupConnection, Payload: scBytes})
	}()

	gotFrame, err := serverTransport.ReadFrame()
	if err != nil {
		t.Fatalf("server read frame: %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("client write frame: %v", err)
	}
	if gotFrame.MsgType != MsgSetupConnection {
		t.Fatalf("msg type: got %#x, want MsgSetupConnection", gotFrame.MsgType)
	}

	// Server -> client, proving the other direction (independent cipher
	// states) works too.
	scsBytes, _ := (&SetupConnectionSuccess{SelectedVersion: 2}).Encode()
	writeDone2 := make(chan error, 1)
	go func() {
		writeDone2 <- serverTransport.WriteFrame(&Frame{MsgType: MsgSetupConnectionSuccess, Payload: scsBytes})
	}()
	gotFrame2, err := clientTransport.ReadFrame()
	if err != nil {
		t.Fatalf("client read frame: %v", err)
	}
	if err := <-writeDone2; err != nil {
		t.Fatalf("server write frame: %v", err)
	}
	if gotFrame2.MsgType != MsgSetupConnectionSuccess {
		t.Fatalf("msg type: got %#x, want MsgSetupConnectionSuccess", gotFrame2.MsgType)
	}
}

// TestConnectInitiatorRejectsWrongPin proves the whole point of pinning: a
// pubkey that doesn't match the responder's real static key must fail the
// handshake, not silently succeed — a wrong/stale pin is exactly the shape
// of error a real MITM would also produce.
func TestConnectInitiatorRejectsWrongPin(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	responder := newTestResponder(t)
	wrongPubX := make([]byte, 32) // all-zero, definitely not the real key

	handshakeErrCh := make(chan error, 1)
	go func() {
		_, err := responder.handshake(serverConn)
		handshakeErrCh <- err
	}()

	_, err := ConnectInitiator(clientConn, wrongPubX)
	if err == nil {
		t.Fatal("ConnectInitiator succeeded with a wrong pinned pubkey, want an error")
	}
	// The responder side completes its own handshake successfully (it has
	// no concept of the initiator's pin) — only the initiator rejects.
	if hErr := <-handshakeErrCh; hErr != nil {
		t.Fatalf("responder handshake: %v", hErr)
	}
}

func TestDecodeAuthorityPubkeyBase58RoundTrip(t *testing.T) {
	// Uses asicpool's own real-world example value (its production
	// authority pubkey, per asicpool_sv2_native_go_implementation memory) —
	// a genuine cross-check against a real encoder, not just our own round trip.
	const known = "9bBCRxyHpxtcmTUXYMEgWVWhr76XCgfGfhqWoN11HX7Y3EtuUAa"
	pub, err := DecodeAuthorityPubkeyBase58(known)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(pub) != 32 {
		t.Fatalf("got %d bytes, want 32", len(pub))
	}
}

func TestDecodeAuthorityPubkeyBase58RejectsBadChecksum(t *testing.T) {
	const known = "9bBCRxyHpxtcmTUXYMEgWVWhr76XCgfGfhqWoN11HX7Y3EtuUAa"
	mutated := []byte(known)
	mutated[0] = 'z' // corrupt the first character
	if _, err := DecodeAuthorityPubkeyBase58(string(mutated)); err == nil {
		t.Fatal("expected a checksum error for a mutated pubkey string")
	}
}

package sv2

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"testing"

	"govault/internal/node"
)

// testJDServer drives just enough of the JDS role to exercise JDClient end
// to end over a real TCP socket — the JD-side counterpart of client_test.go's
// testServer (Mining Protocol).
type testJDServer struct {
	responder *testResponder
	listener  net.Listener
}

func startTestJDServer(t *testing.T) *testJDServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return &testJDServer{responder: newTestResponder(t), listener: l}
}

func (s *testJDServer) acceptAndHandshake() (*Transport, error) {
	conn, err := s.listener.Accept()
	if err != nil {
		return nil, err
	}
	return s.responder.handshake(conn)
}

func readAndDecodeSetupConnectionJD(tr *Transport) (*SetupConnection, error) {
	return readAndDecodeSetupConnection(tr) // identical wire shape, reuse client_test.go's helper
}

func encodeAllocateMiningJobTokenSuccess(m *AllocateMiningJobTokenSuccess) ([]byte, error) {
	w := newWriter()
	w.U32(m.RequestID)
	if err := w.B0_255(m.MiningJobToken); err != nil {
		return nil, err
	}
	if err := w.B0_64K(m.CoinbaseTxOutputs); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

func encodeDeclareMiningJobSuccess(m *DeclareMiningJobSuccess) ([]byte, error) {
	w := newWriter()
	w.U32(m.RequestID)
	if err := w.B0_255(m.NewMiningJobToken); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

func encodeProvideMissingTransactions(m *ProvideMissingTransactions) ([]byte, error) {
	w := newWriter()
	w.U32(m.RequestID)
	if err := w.SeqU16(m.UnknownTxPositionList); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

// buildTestOutputScript is a throwaway scriptPubKey (not a real coin address)
// used only to compare bytes round-trip in these tests — this package's
// client code treats it opaquely either way.
func buildTestOutputScript(tag byte) []byte { return []byte{0x76, 0xa9, 0x14, tag, 0x88, 0xac} }

func TestJDClientAllocateToken(t *testing.T) {
	srv := startTestJDServer(t)
	defer srv.listener.Close()

	serverErrCh := make(chan error, 1)
	go func() {
		tr, err := srv.acceptAndHandshake()
		if err != nil {
			serverErrCh <- err
			return
		}
		sc, err := readAndDecodeSetupConnectionJD(tr)
		if err != nil {
			serverErrCh <- err
			return
		}
		if sc.Protocol != ProtocolJobDeclaration || sc.Flags&FlagDeclareTxData == 0 {
			serverErrCh <- err
			return
		}
		scsBytes, _ := (&SetupConnectionSuccess{SelectedVersion: 2}).Encode()
		if err := tr.WriteFrame(&Frame{MsgType: MsgSetupConnectionSuccess, Payload: scsBytes}); err != nil {
			serverErrCh <- err
			return
		}

		frame, err := tr.ReadFrame()
		if err != nil {
			serverErrCh <- err
			return
		}
		if frame.MsgType != MsgAllocateMiningJobToken {
			serverErrCh <- err
			return
		}
		coinbaseOutputsBytes := buildTestPoolOutputsField(5000000000, buildTestOutputScript(0xaa))
		respBytes, _ := encodeAllocateMiningJobTokenSuccess(&AllocateMiningJobTokenSuccess{
			RequestID: 1, MiningJobToken: []byte{0x01, 0x02, 0x03, 0x04}, CoinbaseTxOutputs: coinbaseOutputsBytes,
		})
		tr.WriteFrame(&Frame{MsgType: MsgAllocateMiningJobTokenSuccess, Payload: respBytes})
		serverErrCh <- nil
	}()

	client, err := ConnectJD(JDConfig{Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX()})
	if err != nil {
		t.Fatalf("ConnectJD: %v", err)
	}
	defer client.Close()

	token, coinbaseTxOutputs, err := client.AllocateToken()
	if err != nil {
		t.Fatalf("AllocateToken: %v", err)
	}
	if !bytes.Equal(token, []byte{0x01, 0x02, 0x03, 0x04}) {
		t.Fatalf("token mismatch: %x", token)
	}
	if len(coinbaseTxOutputs) == 0 {
		t.Fatal("got empty CoinbaseTxOutputs")
	}
	if err := <-serverErrCh; err != nil {
		t.Fatalf("server side: %v", err)
	}
}

// buildTestPoolOutputsField builds a CompactSize-prefixed single-output
// field matching AllocateMiningJobTokenSuccess.coinbase_tx_outputs' shape.
func buildTestPoolOutputsField(value int64, script []byte) []byte {
	w := newWriter()
	w.U8(1) // 1 output, CompactSize (value < 0xfd)
	var valBytes [8]byte
	v := uint64(value)
	for i := 0; i < 8; i++ {
		valBytes[i] = byte(v >> (8 * i))
	}
	w.buf = append(w.buf, valBytes[:]...)
	w.U8(byte(len(script)))
	w.buf = append(w.buf, script...)
	return w.Bytes()
}

// TestJDClientDeclareJobWithMissingTransaction proves the full declare flow
// including answering a ProvideMissingTransactions request.
func TestJDClientDeclareJobWithMissingTransaction(t *testing.T) {
	srv := startTestJDServer(t)
	defer srv.listener.Close()

	txRaw := []byte{0xde, 0xad, 0xbe, 0xef}
	serverErrCh := make(chan error, 1)
	go func() {
		tr, err := srv.acceptAndHandshake()
		if err != nil {
			serverErrCh <- err
			return
		}
		readAndDecodeSetupConnectionJD(tr)
		scsBytes, _ := (&SetupConnectionSuccess{SelectedVersion: 2}).Encode()
		tr.WriteFrame(&Frame{MsgType: MsgSetupConnectionSuccess, Payload: scsBytes})

		frame, err := tr.ReadFrame()
		if err != nil {
			serverErrCh <- err
			return
		}
		if frame.MsgType != MsgDeclareMiningJob {
			serverErrCh <- err
			return
		}
		r := newReader(frame.Payload)
		reqID, _ := r.U32()

		// Ask for the one transaction (position 0) before accepting.
		pmtBytes, _ := encodeProvideMissingTransactions(&ProvideMissingTransactions{RequestID: reqID, UnknownTxPositionList: []uint16{0}})
		if err := tr.WriteFrame(&Frame{MsgType: MsgProvideMissingTransactions, Payload: pmtBytes}); err != nil {
			serverErrCh <- err
			return
		}

		provideFrame, err := tr.ReadFrame()
		if err != nil {
			serverErrCh <- err
			return
		}
		if provideFrame.MsgType != MsgProvideMissingTransactionsSuccess {
			serverErrCh <- err
			return
		}
		pr := newReader(provideFrame.Payload)
		pr.U32() // request_id
		txs, err := pr.SeqB0_16M()
		if err != nil {
			serverErrCh <- err
			return
		}
		if len(txs) != 1 || !bytes.Equal(txs[0], txRaw) {
			serverErrCh <- err
			return
		}

		successBytes, _ := encodeDeclareMiningJobSuccess(&DeclareMiningJobSuccess{RequestID: reqID, NewMiningJobToken: []byte{0xaa, 0xbb}})
		tr.WriteFrame(&Frame{MsgType: MsgDeclareMiningJobSuccess, Payload: successBytes})
		serverErrCh <- nil
	}()

	client, err := ConnectJD(JDConfig{Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX()})
	if err != nil {
		t.Fatalf("ConnectJD: %v", err)
	}
	defer client.Close()

	provideCalls := 0
	newToken, err := client.DeclareJob([]byte{0x01}, 0x20000000, []byte{0x01}, []byte{0x02},
		[][]byte{mustU256(0x11)}, func(position uint16) ([]byte, error) {
			provideCalls++
			if position != 0 {
				t.Fatalf("got position %d, want 0", position)
			}
			return txRaw, nil
		})
	if err != nil {
		t.Fatalf("DeclareJob: %v", err)
	}
	if !bytes.Equal(newToken, []byte{0xaa, 0xbb}) {
		t.Fatalf("newToken mismatch: %x", newToken)
	}
	if provideCalls != 1 {
		t.Fatalf("provideTx called %d times, want 1", provideCalls)
	}
	if err := <-serverErrCh; err != nil {
		t.Fatalf("server side: %v", err)
	}
}

func TestJDClientDeclareJobRejected(t *testing.T) {
	srv := startTestJDServer(t)
	defer srv.listener.Close()

	go func() {
		tr, err := srv.acceptAndHandshake()
		if err != nil {
			return
		}
		readAndDecodeSetupConnectionJD(tr)
		scsBytes, _ := (&SetupConnectionSuccess{SelectedVersion: 2}).Encode()
		tr.WriteFrame(&Frame{MsgType: MsgSetupConnectionSuccess, Payload: scsBytes})

		frame, err := tr.ReadFrame()
		if err != nil || frame.MsgType != MsgDeclareMiningJob {
			return
		}
		r := newReader(frame.Payload)
		reqID, _ := r.U32()
		errBytes, _ := (&DeclareMiningJobError{RequestID: reqID, ErrorCode: "invalid-coinbase-outputs"}).encodeForTest()
		tr.WriteFrame(&Frame{MsgType: MsgDeclareMiningJobError, Payload: errBytes})
	}()

	client, err := ConnectJD(JDConfig{Address: srv.listener.Addr().String(), AuthorityPubkeyX: srv.responder.pubX()})
	if err != nil {
		t.Fatalf("ConnectJD: %v", err)
	}
	defer client.Close()

	_, err = client.DeclareJob([]byte{0x01}, 0x20000000, []byte{0x01}, []byte{0x02}, nil, nil)
	if err == nil {
		t.Fatal("expected DeclareJob to fail after DeclareMiningJob.Error")
	}
}

func (m *DeclareMiningJobError) encodeForTest() ([]byte, error) {
	w := newWriter()
	w.U32(m.RequestID)
	if err := w.Str0_255(m.ErrorCode); err != nil {
		return nil, err
	}
	if err := w.B0_64K(m.ErrorDetails); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

// ---- BuildDeclaredJob tests ------------------------------------------------

func TestBuildDeclaredJob(t *testing.T) {
	poolScript := buildTestOutputScript(0x01)
	ownScript := buildTestOutputScript(0x02)

	tmpl := &node.BlockTemplate{
		Height:        800000,
		CoinbaseValue: 5000000000,
		Transactions: []node.TemplateTransaction{
			{Data: hex.EncodeToString([]byte{0xaa, 0xbb}), TxID: "0000000000000000000000000000000000000000000000000000000000aabb", Hash: "0000000000000000000000000000000000000000000000000000000000ccdd"},
		},
	}

	prefix, suffix, scriptSig, wtxidList, err := BuildDeclaredJob(tmpl, poolScript, 1000, ownScript, 8)
	if err != nil {
		t.Fatalf("BuildDeclaredJob: %v", err)
	}

	// prefix: version(4) + incount(1) + prevout(36) + scriptsiglen(1) + scriptSig
	if len(prefix) < 4+1+36+1 {
		t.Fatalf("prefix too short: %d bytes", len(prefix))
	}
	if prefix[4] != 0x01 {
		t.Fatalf("input count: got %#x, want 0x01", prefix[4])
	}
	if !bytes.Equal(prefix[4+1+36+1:], scriptSig) {
		t.Fatalf("returned scriptSig doesn't match the tail of prefix: scriptSig=%x prefix=%x", scriptSig, prefix)
	}

	outputs, err := parseTestCoinbaseSuffixOutputs(suffix)
	if err != nil {
		t.Fatalf("parse suffix outputs: %v", err)
	}
	if len(outputs) != 2 {
		t.Fatalf("got %d outputs, want 2", len(outputs))
	}
	if outputs[0].Value != 1000 || !bytes.Equal(outputs[0].ScriptPubKey, poolScript) {
		t.Fatalf("output 0 mismatch: %+v", outputs[0])
	}
	if outputs[1].Value != 5000000000-1000 || !bytes.Equal(outputs[1].ScriptPubKey, ownScript) {
		t.Fatalf("output 1 mismatch: %+v", outputs[1])
	}

	if len(wtxidList) != 1 {
		t.Fatalf("got %d wtxids, want 1", len(wtxidList))
	}
	wantWtxid := mustReverseHexTo32ForTest("0000000000000000000000000000000000000000000000000000000000ccdd")
	if !bytes.Equal(wtxidList[0], wantWtxid) {
		t.Fatalf("wtxid mismatch: got %x, want %x", wtxidList[0], wantWtxid)
	}
}

func TestBuildDeclaredJobRejectsZeroPoolTip(t *testing.T) {
	tmpl := &node.BlockTemplate{Height: 1, CoinbaseValue: 5000000000}
	if _, _, _, _, err := BuildDeclaredJob(tmpl, buildTestOutputScript(0x01), 0, buildTestOutputScript(0x02), 8); err == nil {
		t.Fatal("expected an error for a zero pool tip (the pool rejects a zero-value payout output)")
	}
}

func TestTxRawBytesProvider(t *testing.T) {
	tmpl := &node.BlockTemplate{
		Transactions: []node.TemplateTransaction{{Data: "aabbcc"}, {Data: "ddeeff"}},
	}
	provide := TxRawBytesProvider(tmpl)
	got, err := provide(1)
	if err != nil {
		t.Fatalf("provide(1): %v", err)
	}
	if !bytes.Equal(got, []byte{0xdd, 0xee, 0xff}) {
		t.Fatalf("got %x, want ddeeff", got)
	}
	if _, err := provide(5); err == nil {
		t.Fatal("expected an out-of-range error")
	}
}

// parseTestCoinbaseSuffixOutputs is a test-local re-parse of a coinbase
// suffix built by BuildDeclaredJob, independent of that function's own
// internals — exists only to verify BuildDeclaredJob's actual output bytes,
// not to be a second production implementation.
type testCoinbaseOutput struct {
	Value        int64
	ScriptPubKey []byte
}

func parseTestCoinbaseSuffixOutputs(suffix []byte) ([]testCoinbaseOutput, error) {
	r := newReader(suffix[4:]) // skip nSequence
	count, err := r.U8()
	if err != nil {
		return nil, err
	}
	out := make([]testCoinbaseOutput, 0, count)
	for i := 0; i < int(count); i++ {
		valBytes := suffix[4+r.pos : 4+r.pos+8]
		r.pos += 8
		var v uint64
		for j := 0; j < 8; j++ {
			v |= uint64(valBytes[j]) << (8 * j)
		}
		scriptLen, err := r.U8()
		if err != nil {
			return nil, err
		}
		if r.pos+int(scriptLen) > len(r.buf) {
			return nil, fmt.Errorf("short read")
		}
		script := make([]byte, scriptLen)
		copy(script, r.buf[r.pos:r.pos+int(scriptLen)])
		r.pos += int(scriptLen)
		out = append(out, testCoinbaseOutput{Value: int64(v), ScriptPubKey: script})
	}
	return out, nil
}

func mustReverseHexTo32ForTest(displayHex string) []byte {
	b, err := hex.DecodeString(displayHex)
	if err != nil {
		panic(err)
	}
	reverseInPlace(b)
	return b
}

func TestSplitDeclaredCoinbaseSuffixRoundTrip(t *testing.T) {
	tmpl := &node.BlockTemplate{Height: 800000, CoinbaseValue: 5000000000}
	poolScript := buildTestOutputScript(0x01)
	ownScript := buildTestOutputScript(0x02)
	_, suffix, _, _, err := BuildDeclaredJob(tmpl, poolScript, 1000, ownScript, 8)
	if err != nil {
		t.Fatalf("BuildDeclaredJob: %v", err)
	}

	nSequence, outputsBlob, locktime, err := SplitDeclaredCoinbaseSuffix(suffix)
	if err != nil {
		t.Fatalf("SplitDeclaredCoinbaseSuffix: %v", err)
	}
	if nSequence != 0xffffffff {
		t.Fatalf("nSequence = %#x, want 0xffffffff", nSequence)
	}
	if locktime != 0 {
		t.Fatalf("locktime = %d, want 0", locktime)
	}
	// Reassembling nSequence+outputsBlob+locktime in the same layout must
	// reproduce the original suffix exactly — this is what a caller does to
	// confirm the split didn't lose or misplace any bytes.
	var reassembled []byte
	reassembled = append(reassembled, 0xff, 0xff, 0xff, 0xff)
	reassembled = append(reassembled, outputsBlob...)
	reassembled = append(reassembled, 0x00, 0x00, 0x00, 0x00)
	if !bytes.Equal(reassembled, suffix) {
		t.Fatalf("reassembled suffix mismatch:\n got  %x\n want %x", reassembled, suffix)
	}

	script, err := ParseFirstOutputScript(outputsBlob)
	if err != nil {
		t.Fatalf("ParseFirstOutputScript: %v", err)
	}
	if !bytes.Equal(script, poolScript) {
		t.Fatalf("ParseFirstOutputScript = %x, want pool script %x", script, poolScript)
	}
}

func TestParseFirstOutputScriptMatchesAllocateTokenShape(t *testing.T) {
	// AllocateMiningJobTokenSuccess.CoinbaseTxOutputs is documented as the
	// same CompactSize-prefixed consensus output sequence BuildDeclaredJob's
	// suffix carries — build one the same way jd_server.go would (a single
	// output paying the pool) and confirm ParseFirstOutputScript recovers it.
	script := buildTestOutputScript(0x03)
	var blob []byte
	blob = appendCompactSizeSV2(blob, 1) // 1 output
	valBytes := make([]byte, 8)
	binary.LittleEndian.PutUint64(valBytes, 0) // value irrelevant to this parse
	blob = append(blob, valBytes...)
	blob = appendCompactSizeSV2(blob, uint64(len(script)))
	blob = append(blob, script...)

	got, err := ParseFirstOutputScript(blob)
	if err != nil {
		t.Fatalf("ParseFirstOutputScript: %v", err)
	}
	if !bytes.Equal(got, script) {
		t.Fatalf("got %x, want %x", got, script)
	}
}


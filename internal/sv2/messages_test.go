package sv2

import (
	"bytes"
	"testing"
)

func mustU256(b byte) []byte {
	v := make([]byte, 32)
	for i := range v {
		v[i] = b
	}
	return v
}

func TestFrameRoundTrip(t *testing.T) {
	in := &Frame{ExtensionType: 0, ChannelMsg: true, MsgType: MsgNewExtendedMiningJob, Payload: []byte{1, 2, 3, 4}}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, in); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	out, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if out.ExtensionType != in.ExtensionType || out.ChannelMsg != in.ChannelMsg || out.MsgType != in.MsgType {
		t.Fatalf("header mismatch: got %+v, want %+v", out, in)
	}
	if !bytes.Equal(out.Payload, in.Payload) {
		t.Fatalf("payload mismatch: got %x, want %x", out.Payload, in.Payload)
	}
}

func TestSetupConnectionEncodeDecode(t *testing.T) {
	in := &SetupConnection{Protocol: ProtocolMining, MinVersion: 2, MaxVersion: 2, Flags: 0,
		EndpointHost: "pool.example", EndpointPort: 34334,
		Vendor: "govault", HardwareVersion: "jdc", Firmware: "v1", DeviceID: "test"}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	// Decode manually via the reader, same shape the real server-side decoder uses
	// (this package has no Decode for its own outbound message — nothing
	// receives SetupConnection in a client).
	r := newReader(b)
	proto, _ := r.U8()
	minV, _ := r.U16()
	maxV, _ := r.U16()
	flags, _ := r.U32()
	host, _ := r.Str0_255()
	port, _ := r.U16()
	vendor, _ := r.Str0_255()
	hw, _ := r.Str0_255()
	fw, _ := r.Str0_255()
	devID, _ := r.Str0_255()
	if !r.Done() {
		t.Fatalf("trailing bytes: %d", len(b)-r.pos)
	}
	if proto != in.Protocol || minV != in.MinVersion || maxV != in.MaxVersion || flags != in.Flags ||
		host != in.EndpointHost || port != in.EndpointPort || vendor != in.Vendor ||
		hw != in.HardwareVersion || fw != in.Firmware || devID != in.DeviceID {
		t.Fatalf("round-trip mismatch")
	}
}

func TestOpenExtendedMiningChannelEncodeDecode(t *testing.T) {
	in := &OpenExtendedMiningChannel{RequestID: 1, UserIdentity: "bc1qtest.worker1",
		NominalHashRate: 1e12, MaxTarget: mustU256(0xff), MinExtranonceSize: 4}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r := newReader(b)
	reqID, _ := r.U32()
	ident, _ := r.Str0_255()
	hashrate, _ := r.F32()
	target, _ := r.U256()
	minExt, _ := r.U16()
	if !r.Done() {
		t.Fatalf("trailing bytes: %d", len(b)-r.pos)
	}
	if reqID != in.RequestID || ident != in.UserIdentity || hashrate != in.NominalHashRate ||
		!bytes.Equal(target, in.MaxTarget) || minExt != in.MinExtranonceSize {
		t.Fatalf("round-trip mismatch")
	}
}

func TestDecodeOpenExtendedMiningChannelSuccess(t *testing.T) {
	w := newWriter()
	w.U32(1)
	w.U32(7)
	w.U256(mustU256(0x00))
	w.U16(4)
	w.B0_32([]byte{0xde, 0xad, 0xbe, 0xef})
	w.U32(0)

	out, err := DecodeOpenExtendedMiningChannelSuccess(w.Bytes())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.RequestID != 1 || out.ChannelID != 7 || out.ExtranonceSize != 4 {
		t.Fatalf("scalar mismatch: %+v", out)
	}
	if !bytes.Equal(out.ExtranoncePrefix, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("ExtranoncePrefix mismatch: %x", out.ExtranoncePrefix)
	}
}

func TestDecodeNewExtendedMiningJob(t *testing.T) {
	w := newWriter()
	w.U32(7)   // channel_id
	w.U32(42)  // job_id
	ntime := uint32(12345)
	w.OptionU32(&ntime)
	w.U32(0x20000000) // version
	w.Bool(true)      // version_rolling_allowed
	w.SeqU256([][]byte{mustU256(0x11), mustU256(0x22)})
	w.B0_64K([]byte{0x01, 0x02})
	w.B0_64K([]byte{0x03, 0x04})

	out, err := DecodeNewExtendedMiningJob(w.Bytes())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.ChannelID != 7 || out.JobID != 42 || out.Version != 0x20000000 || !out.VersionRollingAllowed {
		t.Fatalf("scalar mismatch: %+v", out)
	}
	if out.NTimeStart == nil || *out.NTimeStart != 12345 {
		t.Fatalf("NTimeStart mismatch: %+v", out.NTimeStart)
	}
	if len(out.MerklePath) != 2 {
		t.Fatalf("MerklePath length: got %d, want 2", len(out.MerklePath))
	}
}

func TestSubmitSharesExtendedEncode(t *testing.T) {
	in := &SubmitSharesExtended{ChannelID: 1, SequenceNumber: 5, JobID: 42,
		Nonce: 123456, NTime: 1700000000, Version: 0x20000000, Extranonce: []byte{0x01, 0x02, 0x03, 0x04}}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r := newReader(b)
	chanID, _ := r.U32()
	seq, _ := r.U32()
	jobID, _ := r.U32()
	nonce, _ := r.U32()
	ntime, _ := r.U32()
	version, _ := r.U32()
	extranonce, _ := r.B0_32()
	if !r.Done() {
		t.Fatalf("trailing bytes: %d", len(b)-r.pos)
	}
	if chanID != in.ChannelID || seq != in.SequenceNumber || jobID != in.JobID ||
		nonce != in.Nonce || ntime != in.NTime || version != in.Version {
		t.Fatalf("scalar mismatch")
	}
	if !bytes.Equal(extranonce, in.Extranonce) {
		t.Fatalf("Extranonce mismatch")
	}
}

func TestDecodeSubmitSharesSuccessAndError(t *testing.T) {
	w := newWriter()
	w.U32(1)
	w.U32(5)
	w.U32(1)
	w.U64(1000)
	out, err := DecodeSubmitSharesSuccess(w.Bytes())
	if err != nil {
		t.Fatalf("decode success: %v", err)
	}
	if out.ChannelID != 1 || out.LastSequenceNumber != 5 || out.NewSubmitsAcceptedCount != 1 || out.NewSharesSum != 1000 {
		t.Fatalf("mismatch: %+v", out)
	}

	we := newWriter()
	we.U32(1)
	we.U32(5)
	we.Str0_255("stale-job")
	outErr, err := DecodeSubmitSharesError(we.Bytes())
	if err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if outErr.ErrorCode != "stale-job" {
		t.Fatalf("got %q, want stale-job", outErr.ErrorCode)
	}
}

func TestSetCustomMiningJobEncodeDecode(t *testing.T) {
	in := &SetCustomMiningJob{
		ChannelID: 7, RequestID: 9, MiningJobToken: []byte{0x01, 0x02},
		Version: 0x20000000, PrevHash: mustU256(0xaa), NTimeStart: 1700000000, NBits: 0x1d00ffff,
		CoinbaseTxVersion: 1, CoinbasePrefix: []byte{0x03, 0x01, 0x02, 0x03},
		CoinbaseTxInputNSequence: 0xffffffff, CoinbaseTxOutputs: []byte{0xaa, 0xbb},
		CoinbaseTxLocktime: 0, MerklePath: [][]byte{mustU256(0x01)},
	}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r := newReader(b)
	chanID, _ := r.U32()
	reqID, _ := r.U32()
	token, _ := r.B0_255()
	version, _ := r.U32()
	prevHash, _ := r.U256()
	ntimeStart, _ := r.U32()
	nbits, _ := r.U32()
	cbVersion, _ := r.U32()
	cbPrefix, _ := r.B0_255()
	nSeq, _ := r.U32()
	cbOutputs, _ := r.B0_64K()
	locktime, _ := r.U32()
	merklePath, _ := r.SeqU256()
	if !r.Done() {
		t.Fatalf("trailing bytes: %d", len(b)-r.pos)
	}
	if chanID != in.ChannelID || reqID != in.RequestID || version != in.Version ||
		ntimeStart != in.NTimeStart || nbits != in.NBits || cbVersion != in.CoinbaseTxVersion ||
		nSeq != in.CoinbaseTxInputNSequence || locktime != in.CoinbaseTxLocktime {
		t.Fatalf("scalar mismatch")
	}
	if !bytes.Equal(token, in.MiningJobToken) || !bytes.Equal(prevHash, in.PrevHash) ||
		!bytes.Equal(cbPrefix, in.CoinbasePrefix) || !bytes.Equal(cbOutputs, in.CoinbaseTxOutputs) {
		t.Fatalf("byte-field mismatch")
	}
	if len(merklePath) != 1 || !bytes.Equal(merklePath[0], mustU256(0x01)) {
		t.Fatalf("MerklePath mismatch")
	}
}

func TestDecodeSetCustomMiningJobSuccessAndError(t *testing.T) {
	w := newWriter()
	w.U32(7)
	w.U32(9)
	w.U32(42)
	out, err := DecodeSetCustomMiningJobSuccess(w.Bytes())
	if err != nil {
		t.Fatalf("decode success: %v", err)
	}
	if out.ChannelID != 7 || out.RequestID != 9 || out.JobID != 42 {
		t.Fatalf("mismatch: %+v", out)
	}

	we := newWriter()
	we.U32(7)
	we.U32(9)
	we.Str0_255("unknown-mining-job-token")
	outErr, err := DecodeSetCustomMiningJobError(we.Bytes())
	if err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if outErr.ErrorCode != "unknown-mining-job-token" {
		t.Fatalf("got %q", outErr.ErrorCode)
	}
}

// ---- Job Declaration message tests -----------------------------------

func TestAllocateMiningJobTokenEncode(t *testing.T) {
	in := &AllocateMiningJobToken{UserIdentifier: "govault-jdc", RequestID: 1}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r := newReader(b)
	ident, _ := r.Str0_255()
	reqID, _ := r.U32()
	if !r.Done() {
		t.Fatalf("trailing bytes: %d", len(b)-r.pos)
	}
	if ident != in.UserIdentifier || reqID != in.RequestID {
		t.Fatalf("mismatch")
	}
}

func TestDecodeAllocateMiningJobTokenSuccess(t *testing.T) {
	w := newWriter()
	w.U32(1)
	w.B0_255([]byte{0x01, 0x02, 0x03, 0x04})
	w.B0_64K([]byte{0xaa, 0xbb})
	out, err := DecodeAllocateMiningJobTokenSuccess(w.Bytes())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.RequestID != 1 || !bytes.Equal(out.MiningJobToken, []byte{0x01, 0x02, 0x03, 0x04}) ||
		!bytes.Equal(out.CoinbaseTxOutputs, []byte{0xaa, 0xbb}) {
		t.Fatalf("mismatch: %+v", out)
	}
}

func TestDeclareMiningJobEncode(t *testing.T) {
	in := &DeclareMiningJob{
		RequestID: 2, MiningJobToken: []byte{0xaa}, Version: 0x20000000,
		CoinbaseTxPrefix: []byte{0x01}, CoinbaseTxSuffix: []byte{0x02},
		WtxidList: [][]byte{mustU256(0x11)}, ExcessData: []byte{},
	}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r := newReader(b)
	reqID, _ := r.U32()
	token, _ := r.B0_255()
	version, _ := r.U32()
	prefix, _ := r.B0_64K()
	suffix, _ := r.B0_64K()
	wtxids, _ := r.SeqU256_64K()
	excess, _ := r.B0_64K()
	if !r.Done() {
		t.Fatalf("trailing bytes: %d", len(b)-r.pos)
	}
	if reqID != in.RequestID || version != in.Version {
		t.Fatalf("scalar mismatch")
	}
	if !bytes.Equal(token, in.MiningJobToken) || !bytes.Equal(prefix, in.CoinbaseTxPrefix) ||
		!bytes.Equal(suffix, in.CoinbaseTxSuffix) || len(excess) != 0 {
		t.Fatalf("byte-field mismatch")
	}
	if len(wtxids) != 1 || !bytes.Equal(wtxids[0], mustU256(0x11)) {
		t.Fatalf("WtxidList mismatch")
	}
}

func TestDecodeDeclareMiningJobSuccessAndError(t *testing.T) {
	w := newWriter()
	w.U32(2)
	w.B0_255([]byte{0x01, 0x02})
	out, err := DecodeDeclareMiningJobSuccess(w.Bytes())
	if err != nil {
		t.Fatalf("decode success: %v", err)
	}
	if out.RequestID != 2 || !bytes.Equal(out.NewMiningJobToken, []byte{0x01, 0x02}) {
		t.Fatalf("mismatch: %+v", out)
	}

	we := newWriter()
	we.U32(2)
	we.Str0_255("invalid-coinbase-outputs")
	we.B0_64K([]byte("details"))
	outErr, err := DecodeDeclareMiningJobError(we.Bytes())
	if err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if outErr.ErrorCode != "invalid-coinbase-outputs" || string(outErr.ErrorDetails) != "details" {
		t.Fatalf("mismatch: %+v", outErr)
	}
}

func TestDecodeProvideMissingTransactions(t *testing.T) {
	w := newWriter()
	w.U32(3)
	w.SeqU16([]uint16{0, 2, 5})
	out, err := DecodeProvideMissingTransactions(w.Bytes())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.RequestID != 3 || len(out.UnknownTxPositionList) != 3 || out.UnknownTxPositionList[1] != 2 {
		t.Fatalf("mismatch: %+v", out)
	}
}

func TestProvideMissingTransactionsSuccessEncode(t *testing.T) {
	bigTx := make([]byte, 70000) // exceeds B0_64K's ceiling, proves B0_16M is in play
	for i := range bigTx {
		bigTx[i] = byte(i)
	}
	in := &ProvideMissingTransactionsSuccess{RequestID: 3, TransactionList: [][]byte{{0x01, 0x02}, bigTx}}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r := newReader(b)
	reqID, _ := r.U32()
	txs, err := r.SeqB0_16M()
	if err != nil {
		t.Fatalf("decode tx list: %v", err)
	}
	if !r.Done() {
		t.Fatalf("trailing bytes: %d", len(b)-r.pos)
	}
	if reqID != 3 || len(txs) != 2 {
		t.Fatalf("mismatch")
	}
	if !bytes.Equal(txs[1], bigTx) {
		t.Fatalf("big tx mismatch or truncated: got %d bytes, want %d", len(txs[1]), len(bigTx))
	}
}

func TestPushSolutionEncode(t *testing.T) {
	in := &PushSolution{Extranonce: []byte{0x01, 0x02, 0x03, 0x04}, PrevHash: mustU256(0xff),
		Nonce: 123456, NTime: 1700000000, NBits: 0x1d00ffff, Version: 0x20000000}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	r := newReader(b)
	extranonce, _ := r.B0_32()
	prevHash, _ := r.U256()
	nonce, _ := r.U32()
	ntime, _ := r.U32()
	nbits, _ := r.U32()
	version, _ := r.U32()
	if !r.Done() {
		t.Fatalf("trailing bytes: %d", len(b)-r.pos)
	}
	if nonce != in.Nonce || ntime != in.NTime || nbits != in.NBits || version != in.Version {
		t.Fatalf("scalar mismatch")
	}
	if !bytes.Equal(extranonce, in.Extranonce) || !bytes.Equal(prevHash, in.PrevHash) {
		t.Fatalf("byte-field mismatch")
	}
}

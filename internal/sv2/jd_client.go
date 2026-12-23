package sv2

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"time"

	"govault/internal/node"
)

// jd_client.go is the Job Declaration half of the JDC (the Mining Protocol
// half lives in client.go) — connects to a pool's JD port, allocates a
// token, declares a job built from GoVault's own node's block template, and
// hands the resulting token to a Client.SetCustomMiningJob call on the
// Mining Protocol connection. See docs/SV2_JDC_NOTES.md for the full picture
// and what's still missing around this (the actual wiring between a local
// V1-speaking ASIC and any of this).
//
// DECLARE_TX_DATA (Full-Template mode only): this client always reveals its
// transaction set, matching the mode asicpool's JDS implements (the one that
// lets the pool actually validate a declared job, as opposed to blindly
// trusting a claimed fee number).

// FlagDeclareTxData is SetupConnection's one Job Declaration Protocol flag
// (spec 06-Job-Declaration-Protocol.md §6.4.1) — distinct flag namespace
// from Mining Protocol's FlagRequires* constants, despite sharing bit 0.
const FlagDeclareTxData = 1 << 0

// JDConfig configures a connection to a pool's Job Declaration port.
type JDConfig struct {
	Address          string
	AuthorityPubkeyX []byte
	UserIdentifier   string
	DialTimeout      time.Duration
}

// JDClient drives one Job Declaration Protocol connection. Unlike Client
// (Mining Protocol), every method here is synchronous/blocking — JD is a
// strict request/response exchange per job (allocate, then declare, then
// optionally answer missing-transaction requests), never a background
// stream of unsolicited messages the way job broadcasts are on the mining
// side, so there's no separate Run() loop to race against.
type JDClient struct {
	conn          net.Conn
	tr            *Transport
	nextRequestID uint32
}

// ConnectJD dials cfg.Address, performs the Noise handshake (pinning
// cfg.AuthorityPubkeyX — almost always the SAME pubkey as the Mining
// Protocol connection to the same pool, since asicpool shares one Authority
// across both), and sends SetupConnection with DECLARE_TX_DATA set.
func ConnectJD(cfg JDConfig) (*JDClient, error) {
	timeout := cfg.DialTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	conn, err := net.DialTimeout("tcp", cfg.Address, timeout)
	if err != nil {
		return nil, fmt.Errorf("sv2: dial %s: %w", cfg.Address, err)
	}

	conn.SetDeadline(time.Now().Add(timeout))
	tr, err := ConnectInitiator(conn, cfg.AuthorityPubkeyX)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("sv2: handshake: %w", err)
	}

	host, portStr, _ := net.SplitHostPort(cfg.Address)
	var port uint16
	fmt.Sscanf(portStr, "%d", &port)

	sc := &SetupConnection{
		Protocol: ProtocolJobDeclaration, MinVersion: 2, MaxVersion: 2,
		Flags:        FlagDeclareTxData,
		EndpointHost: host, EndpointPort: port, DeviceID: cfg.UserIdentifier,
	}
	scBytes, err := sc.Encode()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("sv2: encode SetupConnection: %w", err)
	}
	if err := tr.WriteFrame(&Frame{MsgType: MsgSetupConnection, Payload: scBytes}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("sv2: write SetupConnection: %w", err)
	}
	frame, err := tr.ReadFrame()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("sv2: read SetupConnection response: %w", err)
	}
	switch frame.MsgType {
	case MsgSetupConnectionSuccess:
	case MsgSetupConnectionError:
		errMsg, decErr := DecodeSetupConnectionError(frame.Payload)
		conn.Close()
		if decErr != nil {
			return nil, fmt.Errorf("sv2: SetupConnection rejected (undecodable error)")
		}
		return nil, fmt.Errorf("sv2: SetupConnection rejected: %s", errMsg.ErrorCode)
	default:
		conn.Close()
		return nil, fmt.Errorf("sv2: unexpected response to SetupConnection, msg_type %#x", frame.MsgType)
	}

	conn.SetDeadline(time.Time{})
	return &JDClient{conn: conn, tr: tr}, nil
}

func (c *JDClient) Close() error { return c.conn.Close() }

// AllocateToken requests a token for a future job declaration. Returns the
// token and the pool's required coinbase_tx_outputs (whose first output's
// script is the pool's mandatory payout destination — see BuildDeclaredJob's
// doc comment for how a caller is expected to use it).
func (c *JDClient) AllocateToken() (token, coinbaseTxOutputs []byte, err error) {
	c.nextRequestID++
	reqID := c.nextRequestID
	req := &AllocateMiningJobToken{UserIdentifier: "", RequestID: reqID}
	b, err := req.Encode()
	if err != nil {
		return nil, nil, fmt.Errorf("sv2: encode AllocateMiningJobToken: %w", err)
	}
	if err := c.tr.WriteFrame(&Frame{MsgType: MsgAllocateMiningJobToken, Payload: b}); err != nil {
		return nil, nil, fmt.Errorf("sv2: write AllocateMiningJobToken: %w", err)
	}
	frame, err := c.tr.ReadFrame()
	if err != nil {
		return nil, nil, fmt.Errorf("sv2: read AllocateMiningJobToken response: %w", err)
	}
	if frame.MsgType != MsgAllocateMiningJobTokenSuccess {
		return nil, nil, fmt.Errorf("sv2: unexpected response to AllocateMiningJobToken, msg_type %#x", frame.MsgType)
	}
	resp, err := DecodeAllocateMiningJobTokenSuccess(frame.Payload)
	if err != nil {
		return nil, nil, fmt.Errorf("sv2: decode AllocateMiningJobTokenSuccess: %w", err)
	}
	return resp.MiningJobToken, resp.CoinbaseTxOutputs, nil
}

// TxDataProvider resolves the raw bytes (relayed exactly as originally
// received, no re-encoding) of a declared job's transaction at the given
// 0-indexed position (excludes the coinbase) — called only if the pool
// doesn't already have that transaction in its own mempool. GoVault's own
// BuildDeclaredJob already has every transaction's raw data on hand (from
// its own node's getblocktemplate response, which includes full tx hex) —
// see buildDeclaredJobFunc's doc comment for the expected implementation
// shape.
type TxDataProvider func(position uint16) ([]byte, error)

// DeclareJob sends DeclareMiningJob, answers any ProvideMissingTransactions
// the pool asks for via provideTx, and returns the new token
// (DeclareMiningJob.Success.new_mining_job_token) to redeem via
// Client.SetCustomMiningJob on the Mining Protocol connection.
func (c *JDClient) DeclareJob(token []byte, version uint32, coinbaseTxPrefix, coinbaseTxSuffix []byte,
	wtxidList [][]byte, provideTx TxDataProvider) (newToken []byte, err error) {
	c.nextRequestID++
	reqID := c.nextRequestID
	req := &DeclareMiningJob{
		RequestID: reqID, MiningJobToken: token, Version: version,
		CoinbaseTxPrefix: coinbaseTxPrefix, CoinbaseTxSuffix: coinbaseTxSuffix,
		WtxidList: wtxidList, ExcessData: []byte{},
	}
	b, err := req.Encode()
	if err != nil {
		return nil, fmt.Errorf("sv2: encode DeclareMiningJob: %w", err)
	}
	if err := c.tr.WriteFrame(&Frame{MsgType: MsgDeclareMiningJob, Payload: b}); err != nil {
		return nil, fmt.Errorf("sv2: write DeclareMiningJob: %w", err)
	}

	// Loop: the pool may ask for missing transactions zero or more times
	// (in practice at most once per declaration, but the protocol doesn't
	// forbid asking again) before finally responding Success or Error.
	for {
		frame, err := c.tr.ReadFrame()
		if err != nil {
			return nil, fmt.Errorf("sv2: read DeclareMiningJob response: %w", err)
		}
		switch frame.MsgType {
		case MsgProvideMissingTransactions:
			reqMsg, err := DecodeProvideMissingTransactions(frame.Payload)
			if err != nil {
				return nil, fmt.Errorf("sv2: decode ProvideMissingTransactions: %w", err)
			}
			txList := make([][]byte, len(reqMsg.UnknownTxPositionList))
			for i, pos := range reqMsg.UnknownTxPositionList {
				raw, err := provideTx(pos)
				if err != nil {
					return nil, fmt.Errorf("sv2: provide tx at position %d: %w", pos, err)
				}
				txList[i] = raw
			}
			respBytes, err := (&ProvideMissingTransactionsSuccess{RequestID: reqMsg.RequestID, TransactionList: txList}).Encode()
			if err != nil {
				return nil, fmt.Errorf("sv2: encode ProvideMissingTransactions.Success: %w", err)
			}
			if err := c.tr.WriteFrame(&Frame{MsgType: MsgProvideMissingTransactionsSuccess, Payload: respBytes}); err != nil {
				return nil, fmt.Errorf("sv2: write ProvideMissingTransactions.Success: %w", err)
			}
			continue
		case MsgDeclareMiningJobSuccess:
			resp, err := DecodeDeclareMiningJobSuccess(frame.Payload)
			if err != nil {
				return nil, fmt.Errorf("sv2: decode DeclareMiningJobSuccess: %w", err)
			}
			return resp.NewMiningJobToken, nil
		case MsgDeclareMiningJobError:
			errMsg, decErr := DecodeDeclareMiningJobError(frame.Payload)
			if decErr != nil {
				return nil, fmt.Errorf("sv2: DeclareMiningJob rejected (undecodable error)")
			}
			return nil, fmt.Errorf("sv2: DeclareMiningJob rejected: %s", errMsg.ErrorCode)
		default:
			return nil, fmt.Errorf("sv2: unexpected response to DeclareMiningJob, msg_type %#x", frame.MsgType)
		}
	}
}

// PushSolution reports a block found by a downstream miner on a job
// declared through this connection, so the JDS can also propagate it (in
// addition to, not instead of, GoVault's own node.Client.SubmitBlock —
// spec: "the block is always transmitted to the network by JDC through
// SubmitSolution in the Template Distribution Protocol", which GoVault's
// existing SubmitBlock already covers for its own node).
func (c *JDClient) PushSolution(msg *PushSolution) error {
	b, err := msg.Encode()
	if err != nil {
		return fmt.Errorf("sv2: encode PushSolution: %w", err)
	}
	return c.tr.WriteFrame(&Frame{MsgType: MsgPushSolution, Payload: b})
}

// ---- Building a declared job from GoVault's own node ----------------------

// coinbaseOutput is one planned coinbase output, used only while assembling
// BuildDeclaredJob's result.
type coinbaseOutput struct {
	Value        int64
	ScriptPubKey []byte
}

// BuildDeclaredJob assembles a Full-Template-mode job declaration from a
// block template already fetched from GoVault's own node (reuses whatever
// tmpl solo-mining already pulled via node.Client.GetBlockTemplate — this
// does NOT fetch its own template, callers already have one).
//
// poolRequiredOutputScript is the first output's script from
// AllocateMiningJobTokenSuccess.CoinbaseTxOutputs (parsed by the caller —
// JDClient.AllocateToken returns the raw bytes; a caller can reuse
// parseCoinbaseOutputsFieldForTest-shaped logic, or simply take the single
// output most pools will send and extract its script directly). poolTipSats
// is how much of the block's value to actually give that output — the
// spec's own worked example ("Example B") shows this is allowed to be far
// less than the full value, with the rest going to arbitrary outputs the
// JDC adds — which is exactly how a genuinely "sovereign" miner uses this:
// pay the pool only a token amount it's willing to part with (possibly
// zero... except the pool's own validation will reject a literal zero, see
// asicpool's jd_server.go — so this must be at least 1 satoshi) and keep
// the real reward at ownPayoutScript.
//
// extranonceReserve is the channel's extranonce_prefix length + its
// rollable extranonce2 size (the same total OpenExtendedMiningChannelSuccess
// reported) — the scriptSig length byte has to account for it even though
// the actual bytes aren't inserted until later, same reasoning as every
// other coinbase1/2 split in this codebase.
//
// The returned scriptSig is the SAME bytes embedded in coinbaseTxPrefix,
// surfaced separately because SetCustomMiningJob's own CoinbasePrefix field
// (redeeming this declaration on the Mining Protocol connection) wants just
// the scriptSig alone — no version/input-count/prevout/length-byte wrapper,
// a genuinely different shape than DeclareMiningJob.CoinbaseTxPrefix. See
// asicpool's jd_custom_job.go buildJobFromCustomMiningJob, the authoritative
// consumer this must match byte-for-byte.
func BuildDeclaredJob(tmpl *node.BlockTemplate, poolRequiredOutputScript []byte, poolTipSats int64,
	ownPayoutScript []byte, extranonceReserve int) (coinbaseTxPrefix, coinbaseTxSuffix, scriptSig []byte, wtxidList [][]byte, err error) {
	if poolTipSats <= 0 {
		return nil, nil, nil, nil, fmt.Errorf("sv2: poolTipSats must be positive (pool rejects a zero-value payout output)")
	}
	if poolTipSats > tmpl.CoinbaseValue {
		return nil, nil, nil, nil, fmt.Errorf("sv2: poolTipSats (%d) exceeds the block's total coinbase value (%d)", poolTipSats, tmpl.CoinbaseValue)
	}

	scriptSig = buildDeclareScriptSig(tmpl.Height)
	scriptSigLen := len(scriptSig) + extranonceReserve
	if scriptSigLen > 100 {
		return nil, nil, nil, nil, fmt.Errorf("sv2: scriptSig length %d exceeds the 100-byte consensus limit", scriptSigLen)
	}

	var prefix []byte
	prefix = append(prefix, 0x02, 0x00, 0x00, 0x00) // version 2
	prefix = append(prefix, 0x01)                   // 1 input
	prefix = append(prefix, make([]byte, 32)...)    // prevout hash (coinbase: all-zero)
	prefix = append(prefix, 0xff, 0xff, 0xff, 0xff)  // prevout index
	prefix = append(prefix, byte(scriptSigLen))
	prefix = append(prefix, scriptSig...)

	outputs := []coinbaseOutput{
		{Value: poolTipSats, ScriptPubKey: poolRequiredOutputScript},
	}
	remainder := tmpl.CoinbaseValue - poolTipSats
	if remainder > 0 {
		outputs = append(outputs, coinbaseOutput{Value: remainder, ScriptPubKey: ownPayoutScript})
	}
	// Note: this deliberately does NOT add the SegWit default_witness_commitment
	// output a normal GoVault-built coinbase would (see jobs.go's buildCoinbase) —
	// per spec, coinbase_tx_suffix for Job Declaration carries the FULL final
	// coinbase (unlike NewExtendedMiningJob's stripped convention), so a real
	// SegWit-aware caller would need to add that output AND the witness
	// reserved value. Flagged as a known gap for a SegWit coin — fine for a
	// first cut against a non-SegWit-coinbase-requiring target, but don't
	// assume this is complete for every coin without checking tmpl.DefaultWitnessCommitment.

	var suffix []byte
	suffix = append(suffix, 0xff, 0xff, 0xff, 0xff) // nSequence
	suffix = appendCompactSizeSV2(suffix, uint64(len(outputs)))
	for _, o := range outputs {
		valBytes := make([]byte, 8)
		binary.LittleEndian.PutUint64(valBytes, uint64(o.Value))
		suffix = append(suffix, valBytes...)
		suffix = appendCompactSizeSV2(suffix, uint64(len(o.ScriptPubKey)))
		suffix = append(suffix, o.ScriptPubKey...)
	}
	suffix = append(suffix, 0x00, 0x00, 0x00, 0x00) // locktime

	wtxidList = make([][]byte, len(tmpl.Transactions))
	for i, tx := range tmpl.Transactions {
		// tmpl.Transactions[i].Hash is the wtxid in RPC display-order hex
		// (same for Hash and TxID on a non-SegWit transaction) — reverse to
		// the internal byte order the SV2 wire format carries U256 hash
		// fields in (same convention established on the pool side; see
		// asicpool's reversedHex/jd_server.go for the mirror-image version
		// of this exact conversion).
		hashHex := tx.Hash
		if hashHex == "" {
			hashHex = tx.TxID
		}
		b, decErr := hex.DecodeString(hashHex)
		if decErr != nil {
			return nil, nil, nil, nil, fmt.Errorf("sv2: decode tx %d hash %q: %w", i, hashHex, decErr)
		}
		reverseInPlace(b)
		wtxidList[i] = b
	}

	return prefix, suffix, scriptSig, wtxidList, nil
}

// TxRawBytesProvider returns a TxDataProvider that serves transactions
// directly from an already-fetched block template's own Data field — the
// normal case for GoVault, since its own node already handed over full raw
// tx hex in the SAME getblocktemplate response BuildDeclaredJob used. No
// extra RPC round trip needed (unlike a pool's JDS, which has a DIFFERENT
// node/mempool and genuinely might not already have a given transaction).
func TxRawBytesProvider(tmpl *node.BlockTemplate) TxDataProvider {
	return func(position uint16) ([]byte, error) {
		if int(position) >= len(tmpl.Transactions) {
			return nil, fmt.Errorf("sv2: position %d out of range (%d transactions)", position, len(tmpl.Transactions))
		}
		return hex.DecodeString(tmpl.Transactions[position].Data)
	}
}

// SplitDeclaredCoinbaseSuffix recovers the three discrete pieces
// SetCustomMiningJob's own fields need (CoinbaseTxInputNSequence,
// CoinbaseTxOutputs, CoinbaseTxLocktime) from a coinbaseTxSuffix this
// package built via BuildDeclaredJob. Relies on BuildDeclaredJob's own fixed
// layout (4-byte nSequence, then the CompactSize-prefixed outputs blob, then
// a 4-byte locktime) rather than re-parsing CompactSize generically — safe
// ONLY for a suffix this package produced itself, not an arbitrary one from
// elsewhere.
func SplitDeclaredCoinbaseSuffix(suffix []byte) (nSequence uint32, outputsBlob []byte, locktime uint32, err error) {
	if len(suffix) < 8 {
		return 0, nil, 0, fmt.Errorf("sv2: coinbaseTxSuffix too short (%d bytes)", len(suffix))
	}
	nSequence = binary.LittleEndian.Uint32(suffix[:4])
	outputsBlob = suffix[4 : len(suffix)-4]
	locktime = binary.LittleEndian.Uint32(suffix[len(suffix)-4:])
	return nSequence, outputsBlob, locktime, nil
}

// ParseFirstOutputScript reads just the first output's scriptPubKey out of
// an AllocateMiningJobTokenSuccess.CoinbaseTxOutputs blob (CompactSize count
// + repeated value(8 LE)+CompactSize(scriptlen)+script, same consensus
// output-serialization BuildDeclaredJob's own suffix uses) — this is the
// pool's mandatory payout destination a declaration's first output must pay,
// per jd_client.go's AllocateToken doc comment.
func ParseFirstOutputScript(coinbaseTxOutputs []byte) (script []byte, err error) {
	count, n, err := readCompactSizeSV2(coinbaseTxOutputs)
	if err != nil {
		return nil, fmt.Errorf("sv2: read output count: %w", err)
	}
	if count == 0 {
		return nil, fmt.Errorf("sv2: coinbaseTxOutputs has zero outputs")
	}
	rest := coinbaseTxOutputs[n:]
	if len(rest) < 8 {
		return nil, fmt.Errorf("sv2: truncated output value")
	}
	rest = rest[8:] // value (unused here)
	scriptLen, n2, err := readCompactSizeSV2(rest)
	if err != nil {
		return nil, fmt.Errorf("sv2: read script length: %w", err)
	}
	rest = rest[n2:]
	if uint64(len(rest)) < scriptLen {
		return nil, fmt.Errorf("sv2: truncated output script")
	}
	return rest[:scriptLen], nil
}

// readCompactSizeSV2 is appendCompactSizeSV2's inverse — returns the decoded
// value and how many bytes it consumed.
func readCompactSizeSV2(b []byte) (value uint64, consumed int, err error) {
	if len(b) == 0 {
		return 0, 0, fmt.Errorf("sv2: empty input")
	}
	switch {
	case b[0] < 0xfd:
		return uint64(b[0]), 1, nil
	case b[0] == 0xfd:
		if len(b) < 3 {
			return 0, 0, fmt.Errorf("sv2: truncated 0xfd compact size")
		}
		return uint64(binary.LittleEndian.Uint16(b[1:3])), 3, nil
	case b[0] == 0xfe:
		if len(b) < 5 {
			return 0, 0, fmt.Errorf("sv2: truncated 0xfe compact size")
		}
		return uint64(binary.LittleEndian.Uint32(b[1:5])), 5, nil
	default:
		if len(b) < 9 {
			return 0, 0, fmt.Errorf("sv2: truncated 0xff compact size")
		}
		return binary.LittleEndian.Uint64(b[1:9]), 9, nil
	}
}

// buildDeclareScriptSig is the minimal BIP34-compliant coinbase scriptSig:
// just the height push, no pool tag (a JDC declaring to a remote pool has
// no reason to carry that pool's branding — GoVault's own V1 solo coinbase
// tag logic, internal/stratum/jobs.go's buildScriptSig, is specific to
// GoVault being its own pool for a local ASIC and doesn't apply here).
func buildDeclareScriptSig(height int64) []byte {
	return encodeHeightSV2(height)
}

// encodeHeightSV2 is a local copy of the same minimal-CScriptNum BIP34
// height encoding this codebase already has in internal/stratum/jobs.go's
// encodeHeight — duplicated rather than exported+imported because that
// function is an unexported method-adjacent helper tightly scoped to
// JobManager's own coinbase building; this package needs only the
// encoding itself, not anything else JobManager carries.
func encodeHeightSV2(height int64) []byte {
	if height <= 16 {
		return []byte{byte(0x50 + height)}
	}
	var heightBytes []byte
	h := height
	for h > 0 {
		heightBytes = append(heightBytes, byte(h&0xff))
		h >>= 8
	}
	if heightBytes[len(heightBytes)-1]&0x80 != 0 {
		heightBytes = append(heightBytes, 0x00)
	}
	result := []byte{byte(len(heightBytes))}
	result = append(result, heightBytes...)
	return result
}

func appendCompactSizeSV2(buf []byte, n uint64) []byte {
	switch {
	case n < 0xfd:
		return append(buf, byte(n))
	case n <= 0xffff:
		buf = append(buf, 0xfd)
		return binary.LittleEndian.AppendUint16(buf, uint16(n))
	case n <= 0xffffffff:
		buf = append(buf, 0xfe)
		return binary.LittleEndian.AppendUint32(buf, uint32(n))
	default:
		buf = append(buf, 0xff)
		return binary.LittleEndian.AppendUint64(buf, n)
	}
}

func reverseInPlace(b []byte) {
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
}

package sv2

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// client.go assembles the codec (messages.go), handshake (noise.go), and
// framing (transport.go) pieces into something that actually drives one
// Mining Protocol connection end to end — "Stage C" of asicpool's
// docs/SV2_JOB_DECLARATION.md ("SV2 Sovereign"), the Job Declaration Client
// companion program GoVault is meant to become. This file is the Mining
// Protocol half only: dial, open a channel, track job activation, submit
// shares. Job Declaration's own declare/redeem flow (a separate connection,
// typically to the same pool) is a different file, not built yet.

// Config is what's needed to connect to one SV2 Mining Protocol pool port.
type Config struct {
	Address         string // host:port
	AuthorityPubkeyX []byte // the pool's pinned x-only pubkey (32 bytes) — see DecodeAuthorityPubkeyBase58
	UserIdentity    string // "address.worker", same convention as V1's username field
	NominalHashRate float32
	MaxTarget       []byte // U256; nil defaults to all-0xFF ("no preference")

	Vendor          string
	HardwareVersion string
	Firmware        string
	DeviceID        string

	DialTimeout time.Duration // defaults to 10s
}

// Job is one activated (or about-to-activate) mining job, with everything a
// caller needs to build a block header and submit a share — the Mining
// Protocol counterpart of asicpool's stratum.Job, assembled from whichever
// of NewExtendedMiningJob/SetNewPrevHash/SetCustomMiningJob actually produced
// it (see Client's job-activation state machine below).
type Job struct {
	ChannelID             uint32
	JobID                 uint32
	Version               uint32
	VersionRollingAllowed bool
	MerklePath            [][]byte // ordered from deepest
	CoinbaseTxPrefix      []byte
	CoinbaseTxSuffix      []byte

	// PrevHash/NTimeStart/NBits come from whichever SetNewPrevHash (or, for a
	// custom job, SetCustomMiningJob itself) actually activated this job —
	// a NewExtendedMiningJob alone never carries them.
	PrevHash   []byte
	NTimeStart uint32
	NBits      uint32
}

// Client drives one Mining Protocol connection: one channel, one job-
// activation state machine, shares in and job/result callbacks out.
// Concurrency: Run() owns the read side; SubmitShare and OpenChannel are
// safe to call from other goroutines (both just write a frame and, for
// OpenChannel, wait on a response channel Run() feeds).
type Client struct {
	conn net.Conn
	tr   *Transport
	cfg  Config

	// connected reflects the handshake+SetupConnection outcome: true from
	// the moment Connect returns successfully, false once Run's read loop
	// errors out or Close is called. Safe to read concurrently (e.g. from a
	// status/dashboard goroutine) without touching mu.
	connected atomic.Bool

	mu               sync.Mutex
	channelID        uint32
	channelOpen      bool
	extranoncePrefix []byte
	extranonceSize   uint16
	target           []byte
	lastPrevHash     []byte // most recent SetNewPrevHash.PrevHash, for an immediate-activation job that arrives before any SetNewPrevHash is otherwise relevant
	lastNBits        uint32
	currentJob       *Job
	pendingJobs      map[uint32]*Job // NewExtendedMiningJob with NTimeStart absent, awaiting a matching SetNewPrevHash

	// customJobID/hasCustomJobID track the most recently activated Job
	// Declaration job so handleNewExtendedMiningJob can recognize and
	// ignore the pool's own wire echo of it — see that function's doc
	// comment for why the echo can't just be treated like an ordinary job.
	customJobID    uint32
	hasCustomJobID bool

	seq atomic.Uint32 // SubmitSharesExtended sequence_number counter

	openChannelResultCh chan openChannelResult
	setCustomJobResultCh chan setCustomJobResult

	pendingSharesMu sync.Mutex
	pendingShares   map[uint32]chan shareResult // keyed by sequence_number, for SubmitShareSync

	// Callbacks — called from Run()'s goroutine, so must not block.
	OnJob         func(*Job)
	OnTargetChanged func(target []byte)
	OnShareAccepted func(newSubmitsAcceptedCount uint32, newSharesSum uint64)
	OnShareRejected func(errorCode string)
}

type openChannelResult struct {
	success *OpenExtendedMiningChannelSuccess
	errMsg  string
}

type setCustomJobResult struct {
	success *SetCustomMiningJobSuccess
	errMsg  string
}

// Connect dials cfg.Address, performs the Noise handshake (pinning
// cfg.AuthorityPubkeyX), and sends SetupConnection. It does NOT open a
// channel yet — call OpenChannel next, then Run to start processing.
func Connect(cfg Config) (*Client, error) {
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
		Protocol: ProtocolMining, MinVersion: 2, MaxVersion: 2,
		EndpointHost: host, EndpointPort: port,
		Vendor: cfg.Vendor, HardwareVersion: cfg.HardwareVersion,
		Firmware: cfg.Firmware, DeviceID: cfg.DeviceID,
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
		// nothing in the response we need to act on yet (selected_version,
		// flags — this client doesn't negotiate optional flags today).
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

	conn.SetDeadline(time.Time{}) // clear the dial-phase deadline; Run() manages its own
	c := &Client{
		conn:                 conn,
		tr:                   tr,
		cfg:                  cfg,
		pendingJobs:          make(map[uint32]*Job),
		openChannelResultCh:  make(chan openChannelResult, 1),
		setCustomJobResultCh: make(chan setCustomJobResult, 1),
		pendingShares:        make(map[uint32]chan shareResult),
	}
	c.connected.Store(true)
	return c, nil
}

// IsConnected reports whether the handshake+SetupConnection succeeded and
// Run's read loop hasn't errored out (or Close been called) since.
func (c *Client) IsConnected() bool { return c.connected.Load() }

// OpenChannel sends OpenExtendedMiningChannel and blocks for the response.
// Call once, before Run.
func (c *Client) OpenChannel() error {
	maxTarget := c.cfg.MaxTarget
	if maxTarget == nil {
		maxTarget = make([]byte, 32)
		for i := range maxTarget {
			maxTarget[i] = 0xff
		}
	}
	req := &OpenExtendedMiningChannel{
		RequestID: 1, UserIdentity: c.cfg.UserIdentity,
		NominalHashRate: c.cfg.NominalHashRate, MaxTarget: maxTarget, MinExtranonceSize: 4,
	}
	reqBytes, err := req.Encode()
	if err != nil {
		return fmt.Errorf("sv2: encode OpenExtendedMiningChannel: %w", err)
	}
	if err := c.tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgOpenExtendedMiningChannel, Payload: reqBytes}); err != nil {
		return fmt.Errorf("sv2: write OpenExtendedMiningChannel: %w", err)
	}

	frame, err := c.tr.ReadFrame()
	if err != nil {
		return fmt.Errorf("sv2: read OpenExtendedMiningChannel response: %w", err)
	}
	switch frame.MsgType {
	case MsgOpenExtendedMiningChannelSuccess:
		resp, err := DecodeOpenExtendedMiningChannelSuccess(frame.Payload)
		if err != nil {
			return fmt.Errorf("sv2: decode OpenExtendedMiningChannelSuccess: %w", err)
		}
		c.mu.Lock()
		c.channelID = resp.ChannelID
		c.channelOpen = true
		c.extranoncePrefix = resp.ExtranoncePrefix
		c.extranonceSize = resp.ExtranonceSize
		c.target = resp.Target
		c.mu.Unlock()
		return nil
	case MsgOpenMiningChannelError:
		errMsg, decErr := DecodeOpenMiningChannelError(frame.Payload)
		if decErr != nil {
			return fmt.Errorf("sv2: OpenExtendedMiningChannel rejected (undecodable error)")
		}
		return fmt.Errorf("sv2: OpenExtendedMiningChannel rejected: %s", errMsg.ErrorCode)
	default:
		return fmt.Errorf("sv2: unexpected response to OpenExtendedMiningChannel, msg_type %#x", frame.MsgType)
	}
}

// ChannelInfo returns this client's channel ID, extranonce prefix, and the
// rollable extranonce2 size — everything a caller needs to build shares
// (e.g. task 9's V1-bridge, which maps a downstream ASIC's own extranonce2
// straight through). Only valid after a successful OpenChannel.
func (c *Client) ChannelInfo() (channelID uint32, extranoncePrefix []byte, extranonceSize uint16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channelID, c.extranoncePrefix, c.extranonceSize
}

// Target returns this channel's current target (set by OpenChannel's
// response, updated by any later SetTarget) — U256, same byte-order
// convention every other hash/target field in this package uses.
func (c *Client) Target() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.target
}

// CurrentJob returns the currently active job, or nil if none has activated
// yet (possible right after OpenChannel, before the first NewExtendedMiningJob
// + SetNewPrevHash pair arrives).
func (c *Client) CurrentJob() *Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currentJob
}

// Run processes incoming frames until the connection closes or ctx-less
// error occurs. Blocking — callers run it in its own goroutine. Dispatches
// jobs/target changes/share results to the Client's callback fields.
func (c *Client) Run() error {
	for {
		frame, err := c.tr.ReadFrame()
		if err != nil {
			c.connected.Store(false)
			return err
		}
		switch frame.MsgType {
		case MsgNewExtendedMiningJob:
			c.handleNewExtendedMiningJob(frame.Payload)
		case MsgSetNewPrevHash:
			c.handleSetNewPrevHash(frame.Payload)
		case MsgSetTarget:
			c.handleSetTarget(frame.Payload)
		case MsgSubmitSharesSuccess:
			c.handleSubmitSharesSuccess(frame.Payload)
		case MsgSubmitSharesError:
			c.handleSubmitSharesError(frame.Payload)
		case MsgSetCustomMiningJobSuccess:
			c.handleSetCustomMiningJobSuccess(frame.Payload)
		case MsgSetCustomMiningJobError:
			c.handleSetCustomMiningJobError(frame.Payload)
		default:
			// Unrecognized/unused message types (UpdateChannel.Error, etc.)
			// are silently ignored rather than treated as fatal — matches
			// asicpool server-side channel.go's posture toward anything it
			// doesn't specifically handle.
		}
	}
}

func (c *Client) handleNewExtendedMiningJob(payload []byte) {
	msg, err := DecodeNewExtendedMiningJob(payload)
	if err != nil {
		return
	}

	// A pool echoes a just-redeemed custom job back as a REAL
	// NewExtendedMiningJob frame too (confirmed against asicpool's actual
	// sv2.Server/JDServer — jd_custom_job.go's handleSetCustomMiningJob
	// calls the same ch.sendJob a normal broadcast job uses, it isn't just
	// internal bookkeeping the way an earlier design assumption had it).
	// Without this check, this generic path would re-derive PrevHash/NBits
	// from c.lastPrevHash/c.lastNBits — state a custom job's own
	// SetNewPrevHash-free activation never populates — producing a SECOND,
	// potentially stale Job object that silently clobbers the correct one
	// ActivateCustomJob already installed, and double-fires OnJob. Skip
	// this echo entirely; ActivateCustomJob already did the real
	// activation with the caller's own authoritative fields.
	c.mu.Lock()
	if c.hasCustomJobID && msg.JobID == c.customJobID {
		c.hasCustomJobID = false
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	job := &Job{
		ChannelID: msg.ChannelID, JobID: msg.JobID, Version: msg.Version,
		VersionRollingAllowed: msg.VersionRollingAllowed,
		MerklePath:            msg.MerklePath,
		CoinbaseTxPrefix:      msg.CoinbaseTxPrefix,
		CoinbaseTxSuffix:      msg.CoinbaseTxSuffix,
	}

	c.mu.Lock()
	if msg.NTimeStart != nil {
		// Immediate activation: use whatever prevhash/nbits are already
		// known on this channel (set by the most recent SetNewPrevHash).
		job.NTimeStart = *msg.NTimeStart
		job.PrevHash = c.lastPrevHash
		job.NBits = c.lastNBits
		c.currentJob = job
	} else {
		// Future job: hold until a SetNewPrevHash references this job_id.
		c.pendingJobs[msg.JobID] = job
	}
	c.mu.Unlock()

	if msg.NTimeStart != nil && c.OnJob != nil {
		c.OnJob(job)
	}
}

func (c *Client) handleSetNewPrevHash(payload []byte) {
	msg, err := DecodeSetNewPrevHash(payload)
	if err != nil {
		return
	}

	c.mu.Lock()
	c.lastPrevHash = msg.PrevHash
	c.lastNBits = msg.NBits
	job, ok := c.pendingJobs[msg.JobID]
	if ok {
		job.PrevHash = msg.PrevHash
		job.NTimeStart = msg.NTimeStart
		job.NBits = msg.NBits
		delete(c.pendingJobs, msg.JobID)
		// A new prevhash makes every OTHER still-pending job stale — a
		// future job was always relative to the block this SetNewPrevHash
		// just changed.
		c.pendingJobs = make(map[uint32]*Job)
		c.currentJob = job
	}
	c.mu.Unlock()

	if ok && c.OnJob != nil {
		c.OnJob(job)
	}
}

func (c *Client) handleSetTarget(payload []byte) {
	msg, err := DecodeSetTarget(payload)
	if err != nil {
		return
	}
	c.mu.Lock()
	c.target = msg.Target
	c.mu.Unlock()
	if c.OnTargetChanged != nil {
		c.OnTargetChanged(msg.Target)
	}
}

func (c *Client) handleSubmitSharesSuccess(payload []byte) {
	msg, err := DecodeSubmitSharesSuccess(payload)
	if err != nil {
		return
	}
	c.deliverShareResult(msg.LastSequenceNumber, shareResult{accepted: true})
	if c.OnShareAccepted != nil {
		c.OnShareAccepted(msg.NewSubmitsAcceptedCount, msg.NewSharesSum)
	}
}

func (c *Client) handleSubmitSharesError(payload []byte) {
	msg, err := DecodeSubmitSharesError(payload)
	if err != nil {
		return
	}
	c.deliverShareResult(msg.SequenceNumber, shareResult{accepted: false, reason: msg.ErrorCode})
	if c.OnShareRejected != nil {
		c.OnShareRejected(msg.ErrorCode)
	}
}

// shareResult is what SubmitShareSync waits for — delivered by Run()'s own
// dispatch loop via deliverShareResult, same correlate-by-sequence-number
// pattern SetCustomMiningJob's result channel already uses.
type shareResult struct {
	accepted bool
	reason   string
}

func (c *Client) deliverShareResult(seq uint32, res shareResult) {
	c.pendingSharesMu.Lock()
	ch, ok := c.pendingShares[seq]
	c.pendingSharesMu.Unlock()
	if ok {
		select {
		case ch <- res:
		default:
		}
	}
}

func (c *Client) handleSetCustomMiningJobSuccess(payload []byte) {
	msg, err := DecodeSetCustomMiningJobSuccess(payload)
	if err != nil {
		return
	}

	// Mark this job ID as an expected echo BEFORE handing the result back
	// to SetCustomMiningJob's caller — not after, in ActivateCustomJob.
	// asicpool writes SetCustomMiningJobSuccess then the echoed
	// NewExtendedMiningJob on the SAME connection in that order
	// (jd_custom_job.go's handleSetCustomMiningJob), and Run()'s single
	// read loop processes frames strictly in wire order, so doing it here
	// — synchronously, before the echo frame can possibly be read — closes
	// a real race a live cross-check caught: if this bookkeeping instead
	// waited for the caller's own later ActivateCustomJob call (a separate
	// goroutine, with real scheduling/dispatch latency), the echo could
	// arrive and be mishandled as a brand-new job first.
	c.mu.Lock()
	c.customJobID = msg.JobID
	c.hasCustomJobID = true
	c.mu.Unlock()

	select {
	case c.setCustomJobResultCh <- setCustomJobResult{success: msg}:
	default:
	}
}

func (c *Client) handleSetCustomMiningJobError(payload []byte) {
	msg, err := DecodeSetCustomMiningJobError(payload)
	if err != nil {
		return
	}
	select {
	case c.setCustomJobResultCh <- setCustomJobResult{errMsg: msg.ErrorCode}:
	default:
	}
}

// SubmitShare sends SubmitSharesExtended for jobID. extranonce is this
// client's full contribution to the coinbase (its channel's
// extranonce_prefix is NOT included here — the pool already has it from
// OpenExtendedMiningChannelSuccess and prepends it itself, same convention
// asicpool's own JobToExtendedMiningJob doc comment describes from the
// other side of this exact exchange).
func (c *Client) SubmitShare(jobID uint32, extranonce []byte, nonce, ntime, version uint32) error {
	_, err := c.sendSubmitShares(jobID, extranonce, nonce, ntime, version)
	return err
}

// sendSubmitShares does the actual encode+write, returning the sequence
// number used — shared by both the fire-and-forget SubmitShare and the
// correlated SubmitShareSync below.
func (c *Client) sendSubmitShares(jobID uint32, extranonce []byte, nonce, ntime, version uint32) (uint32, error) {
	c.mu.Lock()
	channelID := c.channelID
	c.mu.Unlock()

	seq := c.seq.Add(1)
	msg := &SubmitSharesExtended{
		ChannelID: channelID, SequenceNumber: seq, JobID: jobID,
		Nonce: nonce, NTime: ntime, Version: version, Extranonce: extranonce,
	}
	b, err := msg.Encode()
	if err != nil {
		return seq, fmt.Errorf("sv2: encode SubmitSharesExtended: %w", err)
	}
	return seq, c.tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSubmitSharesExtended, Payload: b})
}

// SubmitShareSync submits a share and BLOCKS until the pool's
// SubmitSharesSuccess/Error for this exact submission arrives (correlated
// by sequence_number), or timeout elapses. This exists for bridging into
// GoVault's V1 proxy-mode machinery (internal/stratum/server.go's
// OnShareForward callback is synchronous — a local ASIC's share isn't
// acknowledged to IT until the upstream round trip completes, same as the
// existing V1-upstream proxy path's blocking internal/upstream.Client.SubmitShare)
// — anything that doesn't need a synchronous answer should just use
// SubmitShare and the OnShareAccepted/OnShareRejected callbacks instead;
// both this and the callbacks fire for every submission regardless of which
// path was used to send it. Run() must already be looping.
func (c *Client) SubmitShareSync(jobID uint32, extranonce []byte, nonce, ntime, version uint32, timeout time.Duration) (accepted bool, reason string, err error) {
	resultCh := make(chan shareResult, 1)

	// sendSubmitShares mints the sequence number as a side effect of
	// writing the frame — register the pending entry only AFTER it
	// returns, so the key is known, but BEFORE this function can return
	// control to the caller (there's no window for Run()'s dispatch to
	// race ahead of registration: it can't process a response to a frame
	// that hasn't been sent yet).
	seq, sendErr := c.sendSubmitShares(jobID, extranonce, nonce, ntime, version)
	if sendErr != nil {
		return false, "", sendErr
	}
	c.pendingSharesMu.Lock()
	c.pendingShares[seq] = resultCh
	c.pendingSharesMu.Unlock()
	defer func() {
		c.pendingSharesMu.Lock()
		delete(c.pendingShares, seq)
		c.pendingSharesMu.Unlock()
	}()

	select {
	case res := <-resultCh:
		return res.accepted, res.reason, nil
	case <-time.After(timeout):
		return false, "", fmt.Errorf("sv2: timed out waiting for share result (sequence %d)", seq)
	}
}

// SetCustomMiningJob redeems a Job Declaration token on this mining
// connection (Stage B.5's client-side counterpart) and blocks for the
// pool's response. Run() must already be looping (it feeds the response
// back via an internal channel) — call this from a different goroutine
// than Run(), not before starting it.
func (c *Client) SetCustomMiningJob(token []byte, version uint32, prevHash []byte, ntimeStart, nbits uint32,
	coinbaseTxVersion uint32, coinbasePrefix []byte, coinbaseInputNSequence uint32,
	coinbaseTxOutputs []byte, coinbaseLocktime uint32, merklePath [][]byte) (jobID uint32, err error) {
	c.mu.Lock()
	channelID := c.channelID
	c.mu.Unlock()

	msg := &SetCustomMiningJob{
		ChannelID: channelID, RequestID: 1, MiningJobToken: token,
		Version: version, PrevHash: prevHash, NTimeStart: ntimeStart, NBits: nbits,
		CoinbaseTxVersion: coinbaseTxVersion, CoinbasePrefix: coinbasePrefix,
		CoinbaseTxInputNSequence: coinbaseInputNSequence, CoinbaseTxOutputs: coinbaseTxOutputs,
		CoinbaseTxLocktime: coinbaseLocktime, MerklePath: merklePath,
	}
	b, err := msg.Encode()
	if err != nil {
		return 0, fmt.Errorf("sv2: encode SetCustomMiningJob: %w", err)
	}
	if err := c.tr.WriteFrame(&Frame{ChannelMsg: true, MsgType: MsgSetCustomMiningJob, Payload: b}); err != nil {
		return 0, fmt.Errorf("sv2: write SetCustomMiningJob: %w", err)
	}

	select {
	case res := <-c.setCustomJobResultCh:
		if res.errMsg != "" {
			return 0, fmt.Errorf("sv2: SetCustomMiningJob rejected: %s", res.errMsg)
		}
		return res.success.JobID, nil
	case <-time.After(30 * time.Second):
		return 0, fmt.Errorf("sv2: SetCustomMiningJob: timed out waiting for response")
	}
}

// ActivateCustomJob makes a successfully-redeemed Job Declaration job (see
// SetCustomMiningJob) this channel's CurrentJob and fires OnJob exactly like
// a normal pool-broadcast job would. SetCustomMiningJobSuccess itself only
// carries the job_id, so a caller building this Job via jd_client.go's
// BuildDeclaredJob/DeclareJob must supply the same fields it declared and
// call this once SetCustomMiningJob returns successfully — don't wait for
// the job to "arrive" any other way.
//
// Real-server correction (found via a live cross-check against asicpool's
// actual sv2.Server/JDServer, not assumed): an EARLIER version of this doc
// comment claimed a custom job's content "never arrives back over the wire
// on its own." That's wrong — asicpool's handleSetCustomMiningJob calls the
// exact same ch.sendJob a normal broadcast job uses, so the pool also
// echoes a real NewExtendedMiningJob frame for it. handleNewExtendedMiningJob
// recognizes and ignores that echo (via customJobID/hasCustomJobID) so it
// can't double-fire OnJob or clobber the correct state this call just set
// with a second Job built from stale/zero lastPrevHash/lastNBits (a custom
// job never goes through SetNewPrevHash, so that generic path's usual
// assumption doesn't hold for it).
//
// This matters beyond just delivering the job to sv2proxy.Wire's existing
// OnJob→BroadcastUpstreamJob path: without updating currentJob, a LATER
// share forwarded for this job would have its version resolved against
// whatever Mining-Protocol job happened to be active before this one — see
// sv2proxy.Wire's OnShareForward, which reads CurrentJob().Version — a real
// bug class this call exists specifically to prevent.
func (c *Client) ActivateCustomJob(j *Job) {
	c.mu.Lock()
	c.currentJob = j
	c.lastPrevHash = j.PrevHash
	c.lastNBits = j.NBits
	// customJobID/hasCustomJobID are NOT set here — handleSetCustomMiningJobSuccess
	// already sets them, synchronously, before this call can possibly run (see
	// that function's doc comment for why that ordering matters and this one
	// doesn't duplicate it).
	// A redeemed custom job supersedes anything still pending from the
	// ordinary job-broadcast stream — same reasoning handleSetNewPrevHash
	// already applies when an actual SetNewPrevHash arrives.
	c.pendingJobs = make(map[uint32]*Job)
	c.mu.Unlock()

	if c.OnJob != nil {
		c.OnJob(j)
	}
}

// Close closes the underlying connection.
func (c *Client) Close() error {
	c.connected.Store(false)
	return c.conn.Close()
}

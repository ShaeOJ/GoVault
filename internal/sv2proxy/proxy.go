// Package sv2proxy is the glue that wires a Job Declaration Client's SV2
// upstream connection (internal/sv2) into GoVault's existing V1 proxy-mode
// local-server machinery (internal/stratum) — the "stratum.Server proxy
// wiring" piece docs/SV2_JDC_NOTES.md flagged as the last missing link.
//
// Deliberately a separate package rather than code inside internal/sv2 or
// internal/stratum: internal/sv2 is kept a clean protocol-only package with
// no V1-specific imports (see internal/sv2/bridge.go's doc comment), and
// this file needs both internal/stratum AND internal/upstream (for
// upstream.JobParams' shape) — adding that coupling to either existing
// package for this one purpose isn't worth it. Mirrors
// internal/proxysplit's existing precedent of a small glue package sitting
// between stratum.Server and an upstream source.
package sv2proxy

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"govault/internal/stratum"
	"govault/internal/sv2"
	"govault/internal/upstream"
)

// defaultPrefixBytes is how many bytes of the upstream SV2 channel's
// rollable extranonce2 space get reserved as each local miner's own
// identity, leaving the rest as what's actually offered to local ASICs as
// THEIR extranonce2 — same tradeoff stratum.Server.SetProxyMode's existing
// prefixBytes parameter already makes for the V1-upstream case (more prefix
// bytes supports more concurrent local miners, at the cost of less local
// rollable space each). SV2's extranonce2 allocation is typically small
// (asicpool grants 4 bytes today), so this defaults to the minimum that
// still lets more than one local miner connect — bump it explicitly via
// Wire's prefixBytes argument if more concurrent local miners are needed.
const defaultPrefixBytes = 1

// ShareForwardTimeout bounds how long the OnShareForward hook blocks
// waiting for the upstream pool's SubmitSharesSuccess/Error for one
// specific share — stratum/session.go calls OnShareForward synchronously
// per qualifying share (see its own doc/call site), so this is a hard
// ceiling on how long one local miner's share submission can stall the
// session's own read loop.
const ShareForwardTimeout = 10 * time.Second

// Wire connects an already-open sv2.Client (Connect + OpenChannel already
// called by the caller; Run NOT started yet — Wire starts it) to server's
// existing V1 proxy-mode machinery. After this returns, server behaves
// exactly like any other single-upstream V1 proxy mode from the local
// ASIC's point of view: it gets upstream SV2 jobs via ordinary
// mining.notify, and its shares are forwarded over this SV2 channel and
// acknowledged synchronously, same shape internal/appcore's existing
// V1-upstream wiring already uses (that's the thing this mirrors — look at
// how it wires an internal/upstream.Client's OnJob into
// server.BroadcastUpstreamJob and OnShareForward into that client's own
// SubmitShare, and compare against this function's body).
//
// prefixBytes (negative to use defaultPrefixBytes) is how many bytes of the
// channel's rollable extranonce2 are reserved as each local miner's
// identity; the remainder is what's actually offered to local ASICs. 0 is a
// valid, deliberate choice — see config.SV2ProxyConfig.PrefixBytes's doc
// comment for why a caller might want every local ASIC getting a clean
// 4-byte extranonce1 over multi-miner sharing. A positive value must still
// leave at least 1 byte of local room — returns an error rather than wiring
// something broken if the channel's extranonce2 allocation is too small for
// the requested prefixBytes.
func Wire(server *stratum.Server, client *sv2.Client, prefixBytes int) error {
	if prefixBytes < 0 {
		prefixBytes = defaultPrefixBytes
	}
	// 0 is a deliberate, valid choice (see appcore's call site and
	// config.SV2ProxyConfig.PrefixBytes's doc comment — some real ASIC
	// firmware can't handle a non-4-byte extranonce1) — only a negative
	// value (the "not specified" case callers that don't expose this as
	// config should pass) falls back to defaultPrefixBytes.
	_, extranoncePrefix, extranonceSize := client.ChannelInfo()
	localEN2Size := int(extranonceSize) - prefixBytes
	if localEN2Size < 1 {
		return fmt.Errorf("sv2proxy: channel's extranonce2 size (%d) too small to share across local miners with %d prefix byte(s)", extranonceSize, prefixBytes)
	}

	// The upstream SV2 leg has no mask concept — a channel just submits the
	// fully-resolved version directly (see bridge.go's SubmitShareHex doc
	// comment) — but the LOCAL V1 ASIC still does real BIP320 version-
	// rolling negotiation, and BIP320 only sanctions bits 13-28
	// (0x1fffe000) as safe to roll; bits outside that range carry
	// consensus/soft-fork signaling meaning. An all-ones mask here doesn't
	// just get echoed back unused — real ASIC version-rolling hardware is
	// generally built around that standard range, so offering a wider mask
	// than the spec allows can get a real miner rolling bits its own
	// silicon doesn't correctly account for, corrupting every resulting
	// share. Use the standard safe mask, same default handleConfigure
	// already falls back to outside proxy mode.
	server.SetProxyMode(hex.EncodeToString(extranoncePrefix), localEN2Size, prefixBytes, 0x1fffe000)

	client.OnJob = func(j *sv2.Job) {
		bj, err := sv2.JobToBridgeJob(j, true)
		if err != nil {
			// No SetNewPrevHash seen yet on this channel — nothing to
			// broadcast. Not expected in practice (asicpool always sends
			// one before a channel's first job becomes usable), but silently
			// dropping a malformed/premature job is safer than panicking a
			// production proxy over a pool-side protocol oddity.
			return
		}
		server.BroadcastUpstreamJob(&upstream.JobParams{
			JobID: bj.JobID, PrevHash: bj.PrevHash, Coinbase1: bj.Coinbase1, Coinbase2: bj.Coinbase2,
			MerkleBranches: bj.MerkleBranches, Version: bj.Version, NBits: bj.NBits, NTime: bj.NTime,
			CleanJobs: bj.CleanJobs,
		})
	}

	client.OnTargetChanged = func(target []byte) {
		server.SetUpstreamDifficulty(targetToDifficulty(target))
	}

	server.OnShareForward = func(workerName, jobID, fullEN2, ntime, nonce, versionBits string) (bool, string) {
		// versionBits here is the LOCAL miner's raw mining.submit version
		// field — under V1 convention (which this whole session.go code
		// path is shared with, including real V1-pool proxy mode) that's
		// only the rolling DELTA, meant to be XORed against the job's own
		// base version to get the real header version actually hashed
		// (exactly what stratum.buildBlockHeader does for local validation,
		// and exactly why a real share's locally-computed difficulty is
		// correct). SV2 has no such two-part convention — a channel's
		// submitted version IS the complete, final, already-resolved
		// version (see asicpool's SubmitSharesExtendedToSubmission doc
		// comment: masked-replace with an all-ones mask, which only
		// collapses to "use the submitted value directly" if that value
		// already IS the whole version). Forwarding the raw delta
		// unconverted — as the generic V1 path naturally does — hands the
		// pool a tiny, base-less number instead of a real block version,
		// corrupting the header and silently zeroing every share's real
		// difficulty without ever rejecting it outright. Resolve it here,
		// the one place that's SV2-specific, before it goes on the wire.
		fullVersionHex := versionBits
		if versionBits != "" {
			if raw, err := strconv.ParseUint(versionBits, 16, 32); err == nil {
				if job := client.CurrentJob(); job != nil {
					fullVersionHex = fmt.Sprintf("%08x", job.Version^uint32(raw))
				}
			}
		}
		accepted, reason, err := client.SubmitShareHexSync(jobID, fullEN2, ntime, nonce, fullVersionHex, ShareForwardTimeout)
		if err != nil {
			return false, err.Error()
		}
		return accepted, reason
	}

	// Seed the upstream difficulty from whatever target OpenChannel's
	// response already carried — OnTargetChanged only fires on a LATER
	// SetTarget, so without this, UpstreamDifficulty() would read 0 (and
	// therefore forward nothing — session.go's forward condition requires
	// upDiff > 0) until the pool happens to send one.
	server.SetUpstreamDifficulty(targetToDifficulty(client.Target()))

	go client.Run()
	return nil
}

// targetToDifficulty converts an SV2 wire target (32 bytes, the same
// little-endian-integer convention this whole codebase already treats
// every 256-bit hash/target field as for comparison purposes) into a plain
// difficulty float — the shape stratum.Server.SetUpstreamDifficulty
// expects. Reuses stratum.Pdiff1Target so this can never silently diverge
// from the diff-1 reference the rest of this codebase's difficulty math
// already uses.
func targetToDifficulty(target []byte) float64 {
	if len(target) == 0 {
		return 0
	}
	be := make([]byte, len(target))
	for i, b := range target {
		be[len(target)-1-i] = b
	}
	t := new(big.Int).SetBytes(be)
	if t.Sign() == 0 {
		return 0
	}
	diff := new(big.Float).Quo(new(big.Float).SetInt(stratum.Pdiff1Target()), new(big.Float).SetInt(t))
	f, _ := diff.Float64()
	return f
}

package sv2

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"govault/internal/node"
)

// bridge.go is the translation layer between this package's SV2/JD types
// and the plain hex-string shapes GoVault's existing V1 code already uses
// (internal/upstream.JobParams for jobs, internal/upstream.Client.SubmitShare's
// string args for shares) — "task 9" of the JDC work, see
// docs/SV2_JDC_NOTES.md for the full picture.
//
// Deliberately does NOT import internal/upstream or internal/stratum: this
// package is a protocol implementation, not a V1-specific one, and
// upstream.JobParams is a trivial field-for-field struct a caller can build
// directly from BridgeJob with no further transformation needed — adding
// that import here would only couple this package to V1 shapes for zero
// benefit. The actual wiring into stratum.Server's local downstream
// session management (feeding BroadcastUpstreamJob, routing submitted V1
// shares into Client.SubmitShareHex) is NOT done in this package — that's
// integration work in GoVault's appcore/cmd layer, still open (see the
// notes doc's "What's NOT built yet" list).

// BridgeJob is the V1-shaped translation of a Mining-Protocol job (received
// via Client.OnJob) or a redeemed Job Declaration job — same field shapes
// internal/upstream.JobParams already uses, so a caller constructs that
// struct directly from this one, field for field, with no conversion logic
// of its own needed.
type BridgeJob struct {
	JobID          string // hex
	PrevHash       string // Stratum-formatted (4-byte group swap), hex
	Coinbase1      string // hex
	Coinbase2      string // hex
	MerkleBranches []string // hex, each entry ordered from deepest (same order SV2's merkle_path/MerklePath already is)
	Version        string // big-endian hex, V1 convention
	NBits          string // big-endian hex
	NTime          string // big-endian hex
	CleanJobs      bool
}

// JobToBridgeJob converts a Client-delivered Job into V1's hex-string
// convention. clean mirrors V1's mining.notify clean_jobs flag — pass true
// when this job represents a genuinely new block (SetNewPrevHash-activated)
// so a downstream ASIC abandons in-flight work on the old job, matching the
// same semantics asicpool's own shim.go documents on the pool side.
func JobToBridgeJob(j *Job, clean bool) (*BridgeJob, error) {
	if j.PrevHash == nil {
		return nil, fmt.Errorf("sv2: job has no PrevHash yet (no SetNewPrevHash seen on this channel)")
	}
	displayPrevHash := reverseHexCopy(j.PrevHash)
	merkleBranches := make([]string, len(j.MerklePath))
	for i, b := range j.MerklePath {
		merkleBranches[i] = hex.EncodeToString(b)
	}
	return &BridgeJob{
		JobID:          FormatJobID(j.JobID),
		PrevHash:       node.StratumPrevHash(hex.EncodeToString(displayPrevHash)),
		Coinbase1:      hex.EncodeToString(j.CoinbaseTxPrefix),
		Coinbase2:      hex.EncodeToString(j.CoinbaseTxSuffix),
		MerkleBranches: merkleBranches,
		Version:        formatBEHex32(j.Version),
		NBits:          formatBEHex32(j.NBits),
		NTime:          formatBEHex32(j.NTimeStart),
		CleanJobs:      clean,
	}, nil
}

// CustomJobToBridgeJob builds the V1-shaped job for a job THIS client itself
// declared and redeemed via Client.SetCustomMiningJob — unlike a normal
// pool-sent job, a custom job's content never arrives back over the wire
// (SetCustomMiningJobSuccess carries only the job_id), so the caller has to
// supply the same fields it used when building the declaration. Always
// treated as clean=true: from the local downstream ASIC's perspective, a
// freshly redeemed custom job is new work regardless of whether its
// prevhash happens to match whatever the channel's last broadcast job used.
func CustomJobToBridgeJob(jobID, version uint32, prevHash []byte, ntimeStart, nbits uint32,
	coinbaseTxPrefix, coinbaseTxSuffix []byte, merklePath [][]byte) (*BridgeJob, error) {
	j := &Job{
		JobID: jobID, Version: version, PrevHash: prevHash, NTimeStart: ntimeStart, NBits: nbits,
		CoinbaseTxPrefix: coinbaseTxPrefix, CoinbaseTxSuffix: coinbaseTxSuffix, MerklePath: merklePath,
	}
	return JobToBridgeJob(j, true)
}

// FormatJobID / ParseJobID convert between a stratum.Job-style hex job ID
// string (V1 convention, also what asicpool's shim.go uses for the exact
// same reason) and SV2's wire uint32 — same mapping on both ends of this
// bridge so a job ID round-trips identically regardless of which side
// minted it.
func FormatJobID(id uint32) string { return fmt.Sprintf("%x", id) }

func ParseJobID(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("sv2: job ID %q doesn't fit a uint32: %w", s, err)
	}
	return uint32(v), nil
}

func formatBEHex32(v uint32) string {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return hex.EncodeToString(b)
}

func parseBEHex32(s string) (uint32, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return 0, fmt.Errorf("sv2: decode hex %q: %w", s, err)
	}
	if len(b) != 4 {
		return 0, fmt.Errorf("sv2: want 4 bytes, got %d (%q)", len(b), s)
	}
	return binary.BigEndian.Uint32(b), nil
}

func reverseHexCopy(b []byte) []byte {
	out := make([]byte, len(b))
	for i, v := range b {
		out[len(b)-1-i] = v
	}
	return out
}

// SubmitShareHex is a convenience wrapper over SubmitShare taking the exact
// hex-string shapes V1 code already works with (same argument shape as
// internal/upstream.Client.SubmitShare, minus the worker name — a
// SubmitSharesExtended share has no per-share worker field at all, identity
// is the whole channel) — a caller forwarding a local V1 share upstream
// over this SV2 channel can pass its fields straight through with no
// reformatting beyond this one call.
func (c *Client) SubmitShareHex(jobIDHex, extranonceHex, ntimeHex, nonceHex, versionHex string) error {
	jobID, extranonce, nonce, ntime, version, err := c.parseShareHexArgs(jobIDHex, extranonceHex, ntimeHex, nonceHex, versionHex)
	if err != nil {
		return err
	}
	return c.SubmitShare(jobID, extranonce, nonce, ntime, version)
}

// SubmitShareHexSync is SubmitShareHex's blocking counterpart (see
// Client.SubmitShareSync's doc comment for why this exists) — same hex-
// string argument shape internal/upstream.Client.SubmitShare uses, so a
// caller forwarding shares from GoVault's existing V1 proxy-mode session
// code (stratum.Server's OnShareForward callback) can be a near-literal
// drop-in for that function.
func (c *Client) SubmitShareHexSync(jobIDHex, extranonceHex, ntimeHex, nonceHex, versionHex string, timeout time.Duration) (accepted bool, reason string, err error) {
	jobID, extranonce, nonce, ntime, version, err := c.parseShareHexArgs(jobIDHex, extranonceHex, ntimeHex, nonceHex, versionHex)
	if err != nil {
		return false, "", err
	}
	return c.SubmitShareSync(jobID, extranonce, nonce, ntime, version, timeout)
}

func (c *Client) parseShareHexArgs(jobIDHex, extranonceHex, ntimeHex, nonceHex, versionHex string) (jobID uint32, extranonce []byte, nonce, ntime, version uint32, err error) {
	jobID, err = ParseJobID(jobIDHex)
	if err != nil {
		return 0, nil, 0, 0, 0, err
	}
	extranonce, err = hex.DecodeString(extranonceHex)
	if err != nil {
		return 0, nil, 0, 0, 0, fmt.Errorf("sv2: decode extranonce %q: %w", extranonceHex, err)
	}
	ntime, err = parseBEHex32(ntimeHex)
	if err != nil {
		return 0, nil, 0, 0, 0, fmt.Errorf("sv2: ntime: %w", err)
	}
	nonce, err = parseBEHex32(nonceHex)
	if err != nil {
		return 0, nil, 0, 0, 0, fmt.Errorf("sv2: nonce: %w", err)
	}
	// SV2 miners submit the fully-rolled header version directly (no
	// separate mask/bits negotiation the way V1's mining.configure works) —
	// same reasoning asicpool's SubmitSharesExtendedToSubmission doc comment
	// gives on the pool side of this exact exchange. If versionHex is empty
	// (a downstream ASIC that didn't negotiate version rolling at all),
	// fall back to this job's own version unmodified.
	if versionHex != "" {
		version, err = parseBEHex32(versionHex)
		if err != nil {
			return 0, nil, 0, 0, 0, fmt.Errorf("sv2: version: %w", err)
		}
	} else if job := c.CurrentJob(); job != nil {
		version = job.Version
	}
	return jobID, extranonce, nonce, ntime, version, nil
}

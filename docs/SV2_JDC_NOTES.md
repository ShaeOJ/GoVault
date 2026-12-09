# SV2 Job Declaration Client (JDC) in GoVault — handoff notes

Written 2026-12-09 by Claude, for whoever (human or AI agent) picks this up
next — written to be self-contained, not assuming any prior conversation.

## What this is and why

[asicpool](../../asicpool) (a separate Go pool project, module `asicpool`)
built a Stratum V2 pool feature it brands **"SV2 Sovereign"**: Job
Declaration (JDP), the SV2 sub-protocol that lets a miner build its own
block template (choose transactions) instead of just trusting the pool's.
See `asicpool/docs/SV2_JOB_DECLARATION.md` for the full design and staging —
read that first if you need the pool-side picture; this doc only covers
GoVault's side.

Per the SV2 spec, the Job Declaration *client* role (JDC) is NOT meant to
run on ASIC firmware — it runs on a normal companion computer sitting
between a dumb ASIC (which just speaks plain Stratum V1 or V2 Mining
Protocol) and the pool. GoVault (this repo, branded "TheVault" in the UI,
module name `govault`) is exactly the right shape of program to become that
companion: it already has its own node RPC connection, its own local
Stratum V1 server for a downstream ASIC, and a desktop UI. This work is
making GoVault grow a JDC mode.

**"SV2 Sovereign" is the public/brand name for the whole feature** (both
sides — asicpool's pool side and GoVault's client side). Code/package/file
names on both sides stay spec-accurate (`sv2`, `JDServer`, `jd_messages.go`,
etc.) — nothing in either codebase is renamed to match the brand name.

## Where the code lives

`internal/sv2/` in this repo, module `govault`. Everything in it is a
**from-scratch client-side implementation** of SV2 (Mining Protocol + Job
Declaration Protocol), written independently against the public spec
(`github.com/stratum-mining/sv2-spec` on GitHub — fetch the actual files
from there if you need to verify/extend a message layout, don't trust
memory for wire-format details, they're easy to get subtly wrong).

**Why independent, not shared with asicpool:** asicpool has its own
implementation of the exact same protocol (`asicpool/internal/stratum/sv2/`)
from the pool/server side. The two can't share code: separate Go modules
with no dependency relationship, and asicpool's package is under `internal/`
so Go's visibility rules block importing it from outside `asicpool/...` even
if you added a `replace` directive in `go.mod` (internal-package visibility
is based on the *importing* module's own root, not whether you can
technically resolve the import path). So: two independent implementations of
one spec, cross-checked by testing against each other's *behavior*
(hand-rolled test doubles playing the other role), never by sharing code.

### Files, in the order they'd make sense to read

1. **`types.go`** — wire primitives: fixed-width int read/write, the
   variable-length byte-string/sequence types (`B0_32`, `B0_64K`, `B0_255`,
   `B0_16M`, `SEQ0_255[U256]`, `SEQ0_64K[...]`, etc.), all little-endian per
   spec. No protocol knowledge here, just byte plumbing.
2. **`frame.go`** — the 6-byte common message header (extension_type +
   channel_msg bit + msg_type + 3-byte length), and every message-type-ID
   constant for both Mining Protocol and Job Declaration Protocol.
3. **`transport.go`** — wraps frames in the post-handshake AEAD encryption
   (ChaCha20-Poly1305, zero-length AD, chunked if a payload ever exceeds
   ~64KB — none here do, but the spec requires correct chunking regardless).
4. **`noise.go`** — **the hard part.** Noise_NX_Secp256k1+EllSwift_ChaChaPoly_SHA256
   handshake, **initiator side only** (GoVault/JDC is always the initiator;
   a pool is always the responder — asicpool's `noise.go` is the mirror
   image, responder-only). Key things to understand if you touch this:
   - `ConnectInitiator(conn, pinnedPubX)` does the full handshake AND
     verifies the responder's actual static key matches `pinnedPubX` byte
     for byte, AND verifies the responder's self-signed certificate. Both
     checks matter — pinning alone stops a MITM; the cert check additionally
     catches an internally-inconsistent (buggy, not malicious) responder.
     **If this function ever returns a Transport without both checks having
     passed, that's a security regression — don't "simplify" it.**
   - The EllSwift encoding (`ellswift.XSwiftEC`/`EllswiftCreate`/`V2Ecdh`)
     comes from `github.com/btcsuite/btcd/btcec/v2/ellswift` — this is
     Bitcoin Core's own BIP324 (v2 P2P transport) primitive, which the SV2
     spec deliberately reuses. Don't hand-roll this math.
   - `github.com/btcsuite/btcd/btcec/v2` is **pinned to v2.4.0** in `go.mod`.
     Don't let `go get`/`go mod tidy` drift it to v2.5.1 — that version pulls
     in a `go 1.26.10` toolchain requirement for no benefit this code needs
     (same pitfall asicpool hit and documented in its own memory).
   - `DecodeAuthorityPubkeyBase58` parses the base58check string a pool
     operator publishes (e.g. asicpool's admin panel / public config page)
     into the raw 32-byte pubkey `ConnectInitiator` pins against.
5. **`messages.go`** — Mining Protocol message codec, **client subset
   only**: this file only implements `Encode` for messages a client sends
   and `Decode` for messages a client receives (asymmetric on purpose,
   mirrors asicpool's own asymmetric server-side codec — don't "complete"
   it by adding the other direction unless something new actually needs it;
   a few `Encode` methods exist ONLY for test doubles that simulate the
   server side, each commented as such).
6. **`jd_messages.go`** — Job Declaration Protocol codec, client subset.
   Full-Template mode only (the mode where the client reveals its tx set so
   the pool/JDS can actually validate it, vs. Coinbase-only mode's blind
   trust-the-fee-number approach) — matches what asicpool's JDS implements.
7. **`client.go`** — **the actual thing that drives a connection.**
   `Connect` → `OpenChannel` → `Run` (blocking, owns the read side) →
   `SubmitShare`/`SetCustomMiningJob` (safe to call concurrently with `Run`).
   The one subtle piece worth understanding before touching this: the
   **job-activation state machine** in `handleNewExtendedMiningJob`/
   `handleSetNewPrevHash`. Per spec, a job's `NTimeStart` field controls
   activation: *present* means "activate right now against whatever
   prevhash/nbits this channel already has"; *absent* means "future job,
   hold it until a `SetNewPrevHash` naming this exact job_id arrives." Get
   this backwards and jobs silently never activate (this is literally the
   bug asicpool's pool side shipped and had to fix — see its
   `asicpool_sv2_stale_share_bugs_20261208` memory/git history if you want
   the cautionary tale). `handleSetNewPrevHash` also clears every OTHER
   still-pending future job when one activates, since they were only ever
   relative to the block height that prevhash just changed.

### Tests

Every test here uses a **hand-rolled test double playing the other role**
(`noise_test.go`'s `testResponder`, extended by `client_test.go`'s
`testServer`) — never a mock that just returns canned success, and never
(yet) a connection to asicpool's real server. The point of writing a real
(if minimal) responder/server, using the same cryptographic library
primitives, is that it proves genuine interoperability between two
*independently written* implementations of the spec — the same strength of
check asicpool's own test suite uses in reverse (its `handshake_test.go` has
a hand-rolled test *initiator* to drive its real responder).

**What is NOT yet tested, and should be the next real validation step before
going further:** this code has never talked to asicpool's actual
`internal/stratum/sv2.Server`/`JDServer`. Both are real, both run as plain
TCP listeners, both are on the same machine during development — pointing
this `Client` at a locally-run asicpool instance (even just the Mining
Protocol half, not full JD yet) would be a strictly stronger proof than
anything the current test suite can offer, and costs nothing to try: spin up
asicpool with SV2 enabled on some coin, grab its authority pubkey, and try a
real `Connect`+`OpenChannel`+mine-a-synthetic-share round trip against it.

## What's NOT built yet

In rough dependency order:

1. **JD declare/redeem client logic.** This repo has the *codec* (step 6
   above: `AllocateMiningJobToken`, `DeclareMiningJob`, etc.) and the
   *transport* (`SetCustomMiningJob` is even wired into `client.go` already)
   but nothing that actually: (a) builds a real transaction set/coinbase
   from GoVault's own node (it already does this for V1 solo mining — see
   `internal/node/blocktemplate.go` and however `internal/appcore` currently
   drives solo mode — reuse that, don't rebuild template-fetching), (b)
   drives the AllocateMiningJobToken → DeclareMiningJob → (handle
   ProvideMissingTransactions if the pool asks for any raw tx data) →
   DeclareMiningJob.Success flow on a **separate connection** to the JD
   port, and (c) feeds the resulting token into `Client.SetCustomMiningJob`
   on the Mining Protocol connection to actually redeem it.
2. **Bridge to GoVault's existing local V1 server.** The whole point: a real
   ASIC plugged into GoVault via plain Stratum V1 (already works today, see
   `internal/stratum/server.go`) needs to actually mine whatever job this
   new upstream SV2/JD connection produces, and GoVault needs to translate
   the ASIC's V1 shares back into `Client.SubmitShare` calls upstream. This
   is genuinely the only part of Stage C that makes any of the above useful
   to an actual user — steps 1 and this repo's existing code are both solid
   in isolation, but disconnected from each other.
3. **A real cross-check against asicpool**, per the Tests section above —
   ideally before or alongside building 1/2, since it's cheap and would
   catch any wire-format mismatch early rather than after a lot more code
   is built on top of an assumption.
4. **Hardware proof** (a real BitAxe behind this, mining through GoVault to
   asicpool) — the actual Stage D of the asicpool design doc, last step,
   gated on everything above.

## If you're continuing this as a different AI agent

Don't re-derive the spec from memory — fetch the actual files from
`github.com/stratum-mining/sv2-spec` (via `gh api
repos/stratum-mining/sv2-spec/contents/<path>` or the raw GitHub URL) when
you need an exact field layout, same as this session did. The two most
relevant docs there are `05-Mining-Protocol.md` and
`06-Job-Declaration-Protocol.md`; `08-Message-Types.md` has the canonical
wire IDs + channel_msg bits for every message, which is easy to get wrong by
guessing.

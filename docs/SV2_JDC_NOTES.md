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

**Update 2026-12-09: done, twice, and both passed.** Built two temporary,
NOT-committed `cmd/sv2crosscheck` programs (one in each repo — deleted
afterward, nothing persists this as reusable tooling by choice, see below)
and ran them as two separate OS processes talking over real `127.0.0.1`
TCP:
1. **Mining Protocol only:** a synthetic-template asicpool `sv2.Server`
   (`nodeClient: nil`, no real Bitcoin node needed) + this package's real
   `Client`. Handshake → `SetupConnection` → `OpenExtendedMiningChannel` →
   job delivered and correctly activated → `SubmitSharesExtended` →
   `SubmitSharesSuccess`. All real, both processes independently written.
2. **Full JD loop:** asicpool's `sv2.Server` + `sv2.JDServer` together
   (sharing one `Authority`, `JDResolver` wired exactly like Stage B.5
   intends) + this package's `JDClient` + `Client`. `ConnectJD` →
   `AllocateToken` → parsed the pool's real required payout script out of
   the real response bytes → `BuildDeclaredJob` → `DeclareJob` (accepted by
   the real `JDServer`) → got a real token back → separately `Connect` to
   the Mining port → `SetCustomMiningJob` with that token → got a real
   `job_id` back → **confirmed the actual `NewExtendedMiningJob` carrying
   that job_id was delivered to the channel**, not just that the redemption
   call itself returned success.

**What neither run touched, still genuinely unverified:**
`ProvideMissingTransactions` (both runs used an empty transaction set
specifically to dodge it), `PushSolution`, and the BIP34/median-time-past
checks in `handleSetCustomMiningJob` (skipped — the test mining server had
`nodeClient: nil`, and that check is gated on `if s.nodeClient != nil`).
If you reuse the recipe below and want to close one of those gaps, the
empty-tx-set shortcut is the first thing to remove.

**How to redo this** (nothing persists it — rebuild from scratch): in
asicpool, write a `cmd/` program that builds an `Authority`, a
`JobManager`, an `sv2.Server` (`nodeClient` can be `nil` for a protocol-only
check), optionally an `sv2.JDServer` too (needs something satisfying its
unexported `jdNode` interface — Go allows passing a value that structurally
matches an unexported interface's method set even though you can't name the
type yourself, so a tiny `fakeNode` struct in your `cmd/` package's own
`main` package works fine), wire `miningSrv.JDResolver = jdSrv` if testing
JD, `Start()` both, print the authority's `PublicKeyX()` as hex, and block
forever (`select {}`). In GoVault, write a matching throwaway `cmd/`
program using this package's `Connect`/`ConnectJD`/`BuildDeclaredJob` against
that printed pubkey. Run the asicpool side in the background, grab its
printed pubkey, run GoVault's side pointed at it, check the output, kill the
background process, delete both temp directories when done — this is
meant to stay a one-off manual check, not grow into permanent dual-process
test infrastructure in either repo (that would need a different, heavier
design — e.g. a docker-compose-driven CI job — if ever actually wanted).

## Where things stand now (updated after tasks 7-9)

All four pieces originally scoped are now built and tested:
- `client.go` — Mining Protocol `Client`: connect, open a channel, the real
  job-activation state machine (immediate vs. future-job-gated-on-
  SetNewPrevHash), submit shares, redeem a JD token via `SetCustomMiningJob`.
- `jd_client.go` — `JDClient` (allocate/declare/push-solution) +
  `BuildDeclaredJob`, which assembles a real Full-Template-mode declaration
  from a block template already fetched from GoVault's own node (reuses
  whatever solo mining already pulled — doesn't fetch its own template).
  Worth knowing: `BuildDeclaredJob` deliberately gives the pool's required
  payout output only a caller-chosen "tip" and puts the REST of the block's
  real value in a second output paying GoVault's own address — this is the
  actual "sovereign" mechanic (per spec, a JDC may do this; the pool's only
  recourse is paying less for that job). A literal zero tip is rejected
  since asicpool's own JDS requires nonzero.
- `bridge.go` — `JobToBridgeJob` / `CustomJobToBridgeJob` /
  `Client.SubmitShareHex`: translates between this package's types and the
  plain V1 hex-string shapes `internal/upstream.JobParams` and
  `internal/stratum`'s share-submission code already use, without this
  package importing either of those (kept it a clean protocol-only
  package; `upstream.JobParams` is a trivial field-for-field copy from
  `BridgeJob`, no real conversion logic needed on the caller's side).

## What's NOT built yet

(Numbering below is historical — items get struck through as completed
rather than renumbered, so earlier cross-references in commit messages and
memory still point at the right thing.)

1. ~~A real cross-check against asicpool's actual running `sv2.Server`/
   `JDServer`~~ — **done 2026-12-09, see the Tests section above.** Both the
   Mining-Protocol-only path and the full JD declare→redeem→deliver loop
   passed against asicpool's real code. `ProvideMissingTransactions`,
   `PushSolution`, and the BIP34/MTP checks are still unverified (see the
   Tests section for exactly why) — a good target if this is revisited.
3. ~~The stratum.Server proxy-mode wiring~~ — **done, see `internal/sv2proxy`
   (new package).** `Wire(server, client, prefixBytes)` plugs an open
   `sv2.Client` into `stratum.Server`'s EXISTING V1 proxy-mode machinery
   (`SetProxyMode`/`BroadcastUpstreamJob`/`OnShareForward`) — that machinery
   turned out to already be generic enough (shared with the existing
   V1-upstream proxy mode and the dual-pool split mode) that zero changes
   were needed inside `internal/stratum` itself. One real new capability
   this needed in `internal/sv2`: `OnShareForward` is synchronous, but
   `SubmitSharesExtended`'s result arrives async via `Run()`'s dispatch —
   added `Client.SubmitShareSync`/`SubmitShareHexSync` (correlates by
   sequence_number, same pattern `SetCustomMiningJob`'s result channel
   already used). **Cross-checked for real against asicpool's actual
   server, including a real local V1 client** (not just the direct-hook-call
   shortcut) — `mining.subscribe`/`authorize` against the wired local
   server, received a genuine `mining.notify` whose job_id/coinbase/version/
   nbits/ntime matched what asicpool actually broadcast, and
   `OnShareForward` round-tripped through the real upstream connection and
   came back accepted. The one thing this did NOT do: brute-force a real
   passing share through the local V1 session's own validation (used the
   direct `server.OnShareForward(...)` call instead, bypassing that one
   step) — building that would mean reimplementing real coinbase/merkle/
   header construction in a throwaway script, not worth the transcription
   risk for what it would add on top of the job-delivery and share-forward-
   round-trip proof already obtained.
4. ~~The live app couldn't actually use any of this~~ — **done 2026-12-10.**
   New `MiningMode == "sv2proxy"` in `appcore.go` (`config.SV2ProxyConfig` +
   `startSV2Proxy`), structurally parallel to the existing "proxy" (V1
   upstream) mode: a local ASIC speaks plain V1 to GoVault exactly as
   before, GoVault's own upstream leg now speaks SV2 via `sv2proxy.Wire`.
   **Mining Protocol only** — `SV2ProxyConfig.JD` is accepted in config but
   deliberately not acted on: Job Declaration's live-app lifecycle
   (building a template from a local node, re-declaring on every new
   block, redeeming the result) doesn't exist yet and is a bigger, separate
   feature than "can GoVault mine through an SV2 pool at all."
5. **Hardware proof** (a real BitAxe, pointed at a real running GoVault
   instance configured for `sv2proxy` mode, mining through to asicpool) —
   the actual Stage D of the asicpool design doc. This is now the ONLY
   remaining step with no code gaps blocking it — point a BitAxe's stratum
   URL at GoVault's local V1 port (same as any other miner; it never needs
   to know the upstream leg is SV2) and watch logs on both ends. A real
   ASIC's firmware quirks are exactly the kind of thing none of the
   synthetic/CLI cross-checks so far can surface, per asicpool's own
   hardware-integration bug history — the only thing left to actually find
   out is what, if anything, breaks when a real chip is on the other end.

## If you're continuing this as a different AI agent

Don't re-derive the spec from memory — fetch the actual files from
`github.com/stratum-mining/sv2-spec` (via `gh api
repos/stratum-mining/sv2-spec/contents/<path>` or the raw GitHub URL) when
you need an exact field layout, same as this session did. The two most
relevant docs there are `05-Mining-Protocol.md` and
`06-Job-Declaration-Protocol.md`; `08-Message-Types.md` has the canonical
wire IDs + channel_msg bits for every message, which is easy to get wrong by
guessing.

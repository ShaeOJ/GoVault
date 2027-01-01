```
  ┌─────────────────────────────────────────────────────────────┐
  │  ▄▄ TheVault ▄▄   S T R A T U M   T E R M I N A L   //  v1.2.0 │
  │  ── an ASICpool transmission ── 0% custody · 0% bunker ──     │
  └─────────────────────────────────────────────────────────────┘
```

> **INCOMING TRANSMISSION — TheVault v1.2.0**
> The big one: **SV2 Sovereign** — TheVault can now act as a Stratum V2 Job
> Declaration Client. Your ASIC still speaks plain V1 to TheVault exactly
> like ordinary proxy mode, but TheVault's own upstream leg to the pool
> speaks real Stratum V2 — and, when the pool supports Job Declaration,
> TheVault builds the block template itself: picks the transaction set,
> builds the coinbase, and decides how much of the block reward goes to the
> pool's symbolic "tip" versus your own address. The pool only validates
> what you declare; it never picks a transaction. This is the
> transaction-selection half of non-custodial mining — the other half
> (direct-to-your-address payout) TheVault already had.

---

## 🛰️ NEW — SV2 Sovereign mode

A new "Stratum V2 Sovereign" option alongside Solo and Proxy mode. Point it
at a pool's SV2 listener (authority pubkey pinned, Noise-encrypted,
independent from-spec implementation — not shared code with any pool), and:

- **Mining Protocol only** (no Job Declaration): non-custodial SV2 relay —
  the pool still builds the block, but pays your address directly,
  on-chain. Proven on real hardware (a BitAxe mining through a live
  TheVault instance to a real pool, accepted shares, confirmed on both
  ends).
- **Job Declaration enabled** (pool-dependent — needs a pool running a JD
  server, and your own node for TheVault to build templates from): full
  transaction-selection sovereignty. TheVault declares a job on startup and
  redeclares on every new block, automatically. Proven end-to-end on real
  hardware this release — a real ASIC mined genuine accepted shares against
  a job whose transaction set TheVault itself selected from its own node's
  mempool, not a set the pool handed over.

## 🔧 FIX — two real bugs found chasing the real-hardware proof

Getting a second real ASIC working through this mode surfaced two bugs that
had nothing to do with Job Declaration specifically — they affected the
shared SV2 proxy code generally, just hadn't been hit by earlier testing:

- **Version-rolling mask was too permissive.** The local ASIC's
  version-rolling negotiation was being told it could roll *any* bit
  (`0xffffffff`), when only bits 13-28 are safe per BIP320 — the rest carry
  consensus/soft-fork signaling meaning. Real ASIC version-rolling hardware
  is generally built around that standard range; offering a wider mask than
  the spec allows got one real device rolling bits its own silicon didn't
  correctly account for, corrupting every resulting share. Fixed to use the
  standard safe mask.
- **Some ASICs need a clean, standard extranonce.** Sharing one upstream SV2
  channel across multiple local miners works by reserving a byte of the
  channel's extranonce2 space as each miner's identity — which shrinks what
  gets reported to each device and lengthens what's reported as
  extranonce1. Some simpler ASIC firmware hardcodes a fixed-size
  extranonce2 assumption and silently mis-hashes every share if given
  anything else. Fixed by moving the per-miner identity into a part of the
  job no compliant miner ever inspects, instead of extending what's reported
  as extranonce1 — and added a **"Single-miner compatibility mode"** toggle
  (with an in-app explanation) for the rarer devices that still need the
  *full* reported extranonce2 and can't share a channel with a second
  simultaneous local miner.

*(Everything from TheVault v1.0.1 and prior still applies — the Linux
webkit2gtk-4.1 fix, dual-pool hashrate splitting, the shares/sec chart line,
ASICpool pool presets, the CashAddr payout fix, and the standard 1%
dev/pool-support fee, time-sliced into the upstream connection and never
taken from your own payout address.)*

---

## 💾 GET IT

### Windows (full desktop GUI)
- **Installer (recommended):** download **`GoVault-amd64-installer.exe`**, run it, launch from the Start Menu.
- **Portable:** download **`GoVault-windows-amd64.exe`** and double-click — no install.
- Windows 10/11 ships WebView2. If you hit a WebView2 error, grab the runtime from [Microsoft](https://developer.microsoft.com/en-us/microsoft-edge/webview2/).

### macOS
- Apple Silicon: **`GoVault-macos-arm64.zip`** · Intel: **`GoVault-macos-amd64.zip`**
- Unzip, then **right-click `GoVault.app` → Open** (bypasses Gatekeeper; the app is unsigned). Opens normally after the first launch.

### Linux
- x64: **`GoVault-linux-amd64`** · ARM64 / Raspberry Pi: **`GoVault-linux-arm64`**
```bash
# Ubuntu 24.04+ / Pi OS Bookworm+
sudo apt install libgtk-3-0 libwebkit2gtk-4.1-0   # (…-4.0-37 on 22.04 / older)
chmod +x GoVault-linux-* && ./GoVault-linux-*
```

### Headless (edge node / relay — Windows, Linux, macOS)
Prefer a screenless box, or no native GUI build for your platform yet? The
`govault-headless-*` binaries run the same mining core — including SV2
Sovereign mode — with the same dashboard over HTTP — pure Go, every
platform, no GUI libs required.

---

**Requirements:** TheVault talks to a Bitcoin Core (or compatible) node over RPC in solo mode, and also in SV2 Sovereign mode with Job Declaration enabled (to build its own block templates). Make sure your node is up and RPC is enabled before you start. For ZMQ instant-block mode, add `-zmqpubhashblock` to your node too. Proxy mode and SV2 Sovereign without Job Declaration just need an upstream pool — no node required.

```
  // end transmission ── mine like it's yours, because it is ──
```

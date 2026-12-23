package appcore

// jd.go wires asicpool's "SV2 Sovereign" Job Declaration half into GoVault's
// real running app. Everything this file calls (sv2.JDClient,
// sv2.BuildDeclaredJob, sv2.Client.SetCustomMiningJob/ActivateCustomJob) was
// already built and cross-checked against asicpool's own server in earlier
// sessions — see docs/SV2_JDC_NOTES.md and asicpool's
// docs/SV2_JOB_DECLARATION.md for the full picture. What was missing until
// now, and what this file is, is the live-app lifecycle: declaring a fresh
// job on startup and re-declaring on every new block, something only ever
// exercised against hand-rolled test doubles before.
//
// Scope, deliberately: this drives the declare→redeem→activate loop
// correctly, including the part that's exercised on every single forwarded
// share (Client.ActivateCustomJob keeping CurrentJob().Version correct for
// sv2proxy.Wire's version-resolve step). It does NOT add local found-block
// detection/PushSolution — asicpool's own pool-side SetCustomMiningJob
// handler already assembles and submits a found block to the network
// independently the moment a qualifying share arrives (see asicpool's
// jd_custom_job.go, assembleCustomJobBlock), so PushSolution here would be
// complementary propagation, not the only path a found block has to reach
// the network. Flagged as a known, deliberate gap — same discipline the
// rest of this SV2 arc has kept rather than quietly shipping it half-done.
import (
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"govault/internal/coin"
	"govault/internal/config"
	"govault/internal/node"
	"govault/internal/sv2"
)

// startJDLifecycle connects to the pool's Job Declaration port and starts
// the re-declare-on-every-new-block loop. Called from startSV2Proxy only
// when sv2Cfg.JD != nil && sv2Cfg.JD.Enabled — a failure here is logged and
// causes startSV2Proxy to return an error (JD was explicitly asked for; a
// silent fallback to Mining-Protocol-only would hide a real misconfig), but
// once running, a single declare/redeem failure on one block just logs and
// waits for the next block rather than tearing down the whole connection —
// same graceful-degradation posture asicpool's own JD config block doc
// comment established on the pool side.
func (a *App) startJDLifecycle(sv2Cfg config.SV2ProxyConfig, miningClient *sv2.Client, authorityPubkeyX []byte, userIdentity string) error {
	jdCfg := sv2Cfg.JD
	if jdCfg.Address == "" {
		return fmt.Errorf("sv2proxy JD mode is missing required configuration (jd.address)")
	}
	if a.config.Node.Host == "" {
		return fmt.Errorf("sv2proxy JD mode requires a local node connection (config.node) to build its own block templates")
	}

	coinDef := coin.Get(a.config.Mining.Coin)
	ownPayoutScript, err := coin.AddressToScriptPubKey(coinDef, sv2Cfg.PayoutAddress)
	if err != nil {
		return fmt.Errorf("sv2 JD: resolve own payout script: %w", err)
	}

	poolTipSats := jdCfg.PoolTipSats
	if poolTipSats <= 0 {
		poolTipSats = 1 // BuildDeclaredJob/the pool both reject a literal zero
	}

	jdClient, err := sv2.ConnectJD(sv2.JDConfig{
		Address: jdCfg.Address, AuthorityPubkeyX: authorityPubkeyX, UserIdentifier: userIdentity,
	})
	if err != nil {
		return fmt.Errorf("sv2 JD connect: %w", err)
	}

	_, extranoncePrefix, extranonceSize := miningClient.ChannelInfo()
	extranonceReserve := len(extranoncePrefix) + int(extranonceSize)

	decl := &jdDeclarer{
		jd: jdClient, mining: miningClient, nodeClient: a.nodeClient, coinDef: coinDef,
		ownPayoutScript: ownPayoutScript, poolTipSats: poolTipSats, extranonceReserve: extranonceReserve,
		log: a.log,
	}

	a.svcMu.Lock()
	a.jdClient = jdClient
	a.svcMu.Unlock()

	// Declare once up front so the channel has real work the moment local
	// miners connect, same reasoning startSolo's own pre-fetch gives.
	if err := decl.declareAndActivate(); err != nil {
		a.log.Errorf("app", "sv2 JD: initial declare failed (will retry on next block): %v", err)
	}

	mon := node.NewChainMonitor(a.nodeClient, 2*time.Second, coinDef.GBTRules)
	mon.OnNewBlock = func(tmpl *node.BlockTemplate) {
		if err := decl.declareAndActivateFromTemplate(tmpl); err != nil {
			a.log.Errorf("app", "sv2 JD: re-declare on new block (height=%d) failed: %v", tmpl.Height, err)
		}
	}
	mon.SetOnError(func(err error) {
		a.log.Errorf("app", "sv2 JD: chain monitor error: %v", err)
	})

	a.svcMu.Lock()
	a.monitor = mon
	a.svcMu.Unlock()
	mon.Start()

	a.log.Info("app", "sv2 JD (SV2 Sovereign) lifecycle started")
	return nil
}

// jdDeclarer holds everything one declare→redeem→activate cycle needs.
// Stateless across cycles beyond its fixed config — every call fetches a
// fresh template and allocates a fresh token, exactly as the spec expects
// (a Job Declaration token is single-use per job, not a session you keep
// renewing).
type jdDeclarer struct {
	jd         *sv2.JDClient
	mining     *sv2.Client
	nodeClient *node.Client
	coinDef    *coin.CoinDef

	ownPayoutScript   []byte
	poolTipSats       int64
	extranonceReserve int

	log interface {
		Infof(component, format string, args ...interface{})
		Errorf(component, format string, args ...interface{})
	}
}

func (d *jdDeclarer) declareAndActivate() error {
	tmpl, err := d.nodeClient.GetBlockTemplate(d.coinDef.GBTRules)
	if err != nil {
		return fmt.Errorf("get block template: %w", err)
	}
	return d.declareAndActivateFromTemplate(tmpl)
}

func (d *jdDeclarer) declareAndActivateFromTemplate(tmpl *node.BlockTemplate) error {
	token, poolOutputsBlob, err := d.jd.AllocateToken()
	if err != nil {
		return fmt.Errorf("allocate token: %w", err)
	}
	poolScript, err := sv2.ParseFirstOutputScript(poolOutputsBlob)
	if err != nil {
		return fmt.Errorf("parse pool payout script: %w", err)
	}

	prefix, suffix, scriptSig, wtxidList, err := sv2.BuildDeclaredJob(
		tmpl, poolScript, d.poolTipSats, d.ownPayoutScript, d.extranonceReserve,
	)
	if err != nil {
		return fmt.Errorf("build declared job: %w", err)
	}

	newToken, err := d.jd.DeclareJob(token, uint32(tmpl.Version), prefix, suffix, wtxidList, sv2.TxRawBytesProvider(tmpl))
	if err != nil {
		return fmt.Errorf("declare job: %w", err)
	}

	nSequence, outputsBlob, locktime, err := sv2.SplitDeclaredCoinbaseSuffix(suffix)
	if err != nil {
		return fmt.Errorf("split coinbase suffix: %w", err)
	}

	prevHash, err := hex.DecodeString(tmpl.PreviousBlockHash)
	if err != nil {
		return fmt.Errorf("decode previousblockhash: %w", err)
	}
	node.ReverseBytes(prevHash) // display order -> SV2 internal byte order

	nbits64, err := strconv.ParseUint(tmpl.Bits, 16, 32)
	if err != nil {
		return fmt.Errorf("parse bits %q: %w", tmpl.Bits, err)
	}

	merklePath := buildMerklePathForTemplate(tmpl)

	jobID, err := d.mining.SetCustomMiningJob(
		newToken, uint32(tmpl.Version), prevHash, uint32(tmpl.CurTime), uint32(nbits64),
		declareCoinbaseTxVersion, scriptSig, nSequence, outputsBlob, locktime, merklePath,
	)
	if err != nil {
		return fmt.Errorf("redeem via SetCustomMiningJob: %w", err)
	}

	channelID, _, _ := d.mining.ChannelInfo()
	d.mining.ActivateCustomJob(&sv2.Job{
		ChannelID: channelID, JobID: jobID, Version: uint32(tmpl.Version),
		MerklePath:       merklePath,
		CoinbaseTxPrefix: prefix, CoinbaseTxSuffix: suffix,
		PrevHash: prevHash, NTimeStart: uint32(tmpl.CurTime), NBits: uint32(nbits64),
	})

	d.log.Infof("app", "sv2 JD: declared+activated job %d for height=%d (%d txns, pool tip=%d sats)",
		jobID, tmpl.Height, len(tmpl.Transactions), d.poolTipSats)
	return nil
}

// declareCoinbaseTxVersion matches BuildDeclaredJob's own hardcoded
// transaction version (the first 4 bytes of its coinbaseTxPrefix) — kept as
// a named constant here rather than a second magic 2 so the two can never
// silently drift apart.
const declareCoinbaseTxVersion = 2

// buildMerklePathForTemplate computes the coinbase's merkle branches from a
// block template's transaction list — same computation jobs.go's CreateJob
// already does for an ordinary (non-JD) job, duplicated here rather than
// exported+shared because JobManager's version is tightly coupled to
// *stratum.Job/coinbase building and this package deliberately doesn't
// import internal/stratum for sv2proxy mode (see sv2proxy package's own doc
// comment on why internal/sv2 stays V1-free; the same reasoning applies to
// keeping this JD path independent of JobManager).
func buildMerklePathForTemplate(tmpl *node.BlockTemplate) [][]byte {
	if len(tmpl.Transactions) == 0 {
		return nil
	}
	txHashes := make([][]byte, len(tmpl.Transactions))
	for i, tx := range tmpl.Transactions {
		h, _ := hex.DecodeString(tx.TxID)
		node.ReverseBytes(h) // display order -> internal byte order
		txHashes[i] = h
	}
	return node.MerkleBranchesForStratum(txHashes)
}

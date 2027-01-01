// Package appcore holds GoVault's transport-agnostic application core. The same
// App drives the Wails desktop app (via a Wails-backed AppHost) and the headless
// edge node (via an HTTP+SSE AppHost) with no changes to the business logic.
package appcore

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"govault/internal/coin"
	"govault/internal/config"
	"govault/internal/database"
	"govault/internal/devfee"
	"govault/internal/logger"
	"govault/internal/miner"
	"govault/internal/node"
	"govault/internal/proxysplit"
	"govault/internal/stratum"
	"govault/internal/sv2"
	"govault/internal/sv2proxy"
	"govault/internal/update"
	"govault/internal/upstream"
	"govault/internal/version"
)

// App struct bridges all backend subsystems to the Wails frontend.
type App struct {
	ctx context.Context

	config     *config.Config
	log        *logger.Logger
	nodeClient *node.Client
	monitor    *node.ChainMonitor
	zmq        *node.ZMQSubscriber // nil in poll-only or proxy mode
	stratum    *stratum.Server
	registry   *miner.Registry
	stats      *miner.StatsAggregator
	discovery  *miner.Discovery

	upstream *upstream.Client

	// proxyRouter is set instead of upstream when running dual-pool hashrate
	// splitting (config.Proxy.Split.Enabled). nil in every other mode.
	proxyRouter *proxysplit.Router

	// sv2Client is set instead of upstream when running "sv2proxy" mode
	// (config.MiningMode == "sv2proxy") — GoVault's upstream leg speaks SV2
	// Mining Protocol instead of V1. nil in every other mode. See
	// internal/sv2proxy.Wire and startSV2Proxy.
	sv2Client *sv2.Client

	// jdClient is set instead of/alongside sv2Client when sv2proxy mode also
	// has config.SV2Proxy.JD.Enabled — GoVault declares its own jobs to the
	// pool's Job Declaration port and redeems them on sv2Client, rather than
	// just mining whatever the pool broadcasts. nil whenever JD isn't
	// configured. See jd.go (startJDLifecycle) and a.monitor, reused here
	// for JD's own "re-declare on every new block" trigger exactly like
	// solo mode's block-notification wiring.
	jdClient *sv2.JDClient

	// svcMu protects stratum, upstream, proxyRouter, and monitor pointers
	// which are written by Start/StopStratum and read from statsLoop + Wails
	// methods.
	svcMu sync.RWMutex

	// Database persistence
	db     *database.DB
	buffer *database.Buffer

	// Cached node info (protected by netMu)
	networkDiff     float64
	networkHashrate float64
	blockHeight     int64
	netMu           sync.RWMutex

	// Fleet power cache (30s TTL)
	fleetPowerCache miner.FleetPowerStats
	fleetPowerTime  time.Time
	fleetPowerMu    sync.Mutex

	// Recent-share tracking for the dashboard's "Top Share Difficulty" bar
	// graph + last-accepted-share detail panel. In-memory only (seeded from
	// the shares table on startup) — mirrors asicpool's live wallet panel.
	shareBars []ShareBarPoint
	lastShare *LastShareInfo
	shareMu   sync.Mutex

	stopStats     chan struct{}
	stopStatsOnce sync.Once

	// forceQuit is set by Shutdown() so beforeClose knows this close is a real
	// quit (not the window X, which we intercept to keep mining in the background).
	forceQuit bool

	// host abstracts the frontend transport (Wails IPC on desktop, HTTP+SSE when
	// run headless on the edge node) so App can drive either without code changes.
	host AppHost
}

// AppHost is the frontend transport App talks to. The desktop wires a Wails-backed
// host; a headless server wires an SSE/HTTP host. Window controls are no-ops headless.
type AppHost interface {
	Emit(event string, data ...interface{})
	Minimise()
	Hide() // fully hide (no taskbar entry) — used when a tray icon is available
	Show()
	Unminimise()
	Quit()
}

// emit pushes an event to the frontend, guarding against a nil host (e.g. before
// startup wires one).
func (a *App) emit(event string, data ...interface{}) {
	if a.host != nil {
		a.host.Emit(event, data...)
	}
}

// SetHost wires the frontend transport. The desktop passes a Wails-backed host,
// the headless server an SSE host. Must be called before OnStartup.
func (a *App) SetHost(h AppHost) { a.host = h }

// --- In-app updater (GitHub releases) ---

// GetVersion returns the running app version (injected at build time).
func (a *App) GetVersion() string { return version.Version }

// CheckForUpdate queries GitHub for the latest release vs. the running version.
// Never errors on network issues — the reason lands in Info.Error.
func (a *App) CheckForUpdate() update.Info { return update.Check() }

// ApplyUpdate downloads + swaps the binary with the latest release (Windows/
// Linux single-binary builds), then relaunches and quits this instance.
func (a *App) ApplyUpdate() error {
	info := update.Check()
	if info.Error != "" {
		return fmt.Errorf("update check failed: %s", info.Error)
	}
	if !info.Available {
		return fmt.Errorf("already up to date (%s)", info.Current)
	}
	if !info.SelfApplies {
		return fmt.Errorf("automatic update isn't available on this platform — download %s from %s", info.AssetName, info.ReleaseURL)
	}
	if err := update.Apply(info.AssetURL); err != nil {
		return err
	}
	if err := update.Relaunch(); err != nil {
		return fmt.Errorf("update applied but relaunch failed: %w (restart GoVault manually)", err)
	}
	if a.host != nil {
		a.host.Quit()
	} else {
		os.Exit(0)
	}
	return nil
}

// checkUpdatesOnStartup runs a background release check and emits
// "update:available" (with update.Info) if a newer version exists.
func (a *App) checkUpdatesOnStartup() {
	go func() {
		info := update.Check()
		if info.Available && a.host != nil {
			a.host.Emit("update:available", info)
		}
	}()
}

// FleetOverview holds aggregated fleet stats for the Miners page.
type FleetOverview struct {
	TotalHashrate   float64 `json:"totalHashrate"`
	BlockChance     float64 `json:"blockChance"`
	TotalWatts      float64 `json:"totalWatts"`
	PowerResponded  int     `json:"powerResponded"`
	PowerQueried    int     `json:"powerQueried"`
	DailyCost       float64 `json:"dailyCost"`
	ElectricityCost float64 `json:"electricityCost"`
	Efficiency      float64 `json:"efficiency"` // J/TH
}

// NewApp creates a new App application struct.
func NewApp() *App {
	return &App{
		registry:  miner.NewRegistry(),
		stats:     miner.NewStatsAggregator(),
		discovery: miner.NewDiscovery(),
		stopStats: make(chan struct{}),
	}
}

// OnStartup is called when the app starts. SetHost must have been called first.
func (a *App) OnStartup(ctx context.Context) {
	a.ctx = ctx

	// Load config
	cfg, err := config.Load()
	if err != nil {
		fmt.Printf("WARNING: failed to load config: %v, using defaults\n", err)
		cfg = config.Defaults()
	}
	a.config = cfg

	// Initialize logger
	log, err := logger.New(cfg.LogDir(), cfg.App.LogLevel)
	if err != nil {
		fmt.Printf("WARNING: failed to init logger: %v\n", err)
	}
	a.log = log

	if a.log != nil {
		a.log.OnNewEntry = func(entry logger.LogEntry) {
			a.emit("log:entry", entry)
		}
		a.log.Info("app", "GoVault starting up")
	}

	// Initialize database
	db, err := database.Open(cfg.DBPath())
	if err != nil {
		if a.log != nil {
			a.log.Errorf("app", "failed to open database: %v (stats will not persist)", err)
		}
	} else {
		a.db = db
		a.buffer = database.NewBuffer(db)
		a.loadStatsFromDB()
		a.loadShareBarsFromDB()
		if a.log != nil {
			a.log.Infof("app", "database opened at %s", cfg.DBPath())
		}
	}

	// Initialize node client
	a.nodeClient = node.NewClient(
		cfg.Node.Host,
		cfg.Node.Port,
		cfg.Node.Username,
		cfg.Node.Password,
		cfg.Node.UseSSL,
	)

	// Start stats ticker
	go a.statsLoop()

	// Auto-start stratum if configured
	canAutoStart := cfg.Mining.PayoutAddress != "" || cfg.MiningMode == "proxy"
	if cfg.Stratum.AutoStart && canAutoStart {
		go func() {
			time.Sleep(1 * time.Second) // Wait for frontend to be ready
			if err := a.StartStratum(); err != nil {
				a.log.Errorf("app", "auto-start stratum failed: %v", err)
			}
		}()
	}
}

// OnDomReady is called after the frontend dom is ready.
func (a *App) OnDomReady(ctx context.Context) {
	// Try connecting to node
	go a.refreshNodeInfo()
	// Check GitHub for a newer release and notify the UI if one exists.
	a.checkUpdatesOnStartup()
}

// OnShutdown is called when the app is closing.
func (a *App) OnShutdown(ctx context.Context) {
	a.stopStatsOnce.Do(func() { close(a.stopStats) })

	a.svcMu.Lock()
	uc := a.upstream
	a.upstream = nil
	router := a.proxyRouter
	a.proxyRouter = nil
	srv := a.stratum
	mon := a.monitor
	a.monitor = nil
	zsub := a.zmq
	a.zmq = nil
	a.svcMu.Unlock()

	if uc != nil {
		uc.Stop()
	}
	if router != nil {
		router.Stop()
	}
	if srv != nil && srv.IsRunning() {
		srv.Stop()
	}
	if zsub != nil {
		zsub.Stop()
	}
	if mon != nil {
		mon.Stop()
	}
	if a.buffer != nil {
		a.buffer.Stop()
	}
	a.saveCumulativeStats()
	if a.db != nil {
		a.db.Close()
	}
	if a.config != nil {
		a.config.Save()
	}
	if a.log != nil {
		a.log.Info("app", "GoVault shutting down")
		a.log.Close()
	}
}

// OnBeforeClose is called when the user clicks the window X. We keep GoVault
// running in the background (mining continues) by minimising the window and
// returning true to veto the quit. A real quit only happens via Shutdown(),
// which sets forceQuit first. Returning true = prevent close.
//
// This deliberately minimises rather than fully hides: a prior version called
// host.Hide() here, but WindowHide()+WindowShow() proved unreliable in testing
// (the window could get stuck invisible with no way to bring it back short of
// force-killing the process, including via a second launch hitting the
// single-instance lock and silently no-op'ing against the stuck instance).
// Minimise() keeps a taskbar entry as a working fallback recovery path even if
// the tray's "Show GoVault" has trouble, at the cost of the taskbar entry
// staying visible while backgrounded.
func (a *App) OnBeforeClose(ctx context.Context) bool {
	if a.forceQuit {
		return false // real quit requested — allow it
	}
	a.emit("app:minimized-to-background")
	a.host.Minimise()
	return true // keep running
}

// Shutdown fully quits GoVault (stops mining and exits). Bound to the UI's
// Shutdown button so users have an explicit, reliable way to kill the app.
func (a *App) Shutdown() {
	a.forceQuit = true
	a.host.Quit()
}

// ShowWindow brings the (possibly hidden) main window back to the foreground.
func (a *App) ShowWindow() {
	if a.host == nil {
		return
	}
	a.host.Show()
	a.host.Unminimise()
}

// === Stratum Control ===

func (a *App) StartStratum() error {
	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()
	if srv != nil && srv.IsRunning() {
		return fmt.Errorf("stratum server already running")
	}

	mode := a.config.MiningMode
	if mode == "" {
		mode = "solo"
	}

	if mode == "proxy" {
		return a.startProxy()
	}
	if mode == "sv2proxy" {
		return a.startSV2Proxy()
	}
	return a.startSolo()
}

func (a *App) startSolo() error {
	if a.config.Mining.PayoutAddress == "" {
		return fmt.Errorf("payout address not configured")
	}

	coinDef := coin.Get(a.config.Mining.Coin)
	a.log.Infof("app", "starting stratum (solo) for %s (%s)", coinDef.Name, coinDef.Symbol)

	srv := stratum.NewServer(
		&a.config.Stratum,
		&a.config.Mining,
		&a.config.Vardiff,
		a.nodeClient,
		a.log,
		coinDef,
	)

	a.svcMu.Lock()
	a.stratum = srv
	a.svcMu.Unlock()

	a.wireStratumCallbacks()

	// Pre-fetch the first block template BEFORE accepting miners so the
	// first reconnecting device gets work immediately.
	// Use a quick client (8s/1 retry) so a manual Start from the UI
	// doesn't block for up to ~90s if the node is slow. If this fails,
	// the chain monitor will fetch the template shortly after anyway.
	quickGBT := node.NewQuickClient(
		a.config.Node.Host, a.config.Node.Port,
		a.config.Node.Username, a.config.Node.Password,
		a.config.Node.UseSSL,
	)
	tmpl, err := quickGBT.GetBlockTemplate(coinDef.GBTRules)
	if err != nil {
		a.log.Errorf("app", "initial block template fetch failed: %v (miners will wait for next poll)", err)
	} else {
		a.stratum.NewBlockTemplate(tmpl)
		a.netMu.Lock()
		a.blockHeight = tmpl.Height
		a.netMu.Unlock()
		a.log.Infof("app", "initial block template ready: height=%d", tmpl.Height)
	}

	if err := a.stratum.Start(); err != nil {
		return err
	}

	// Block-notification wiring.
	//
	// Poll-only mode (no ZMQ endpoint configured): the chain monitor polls
	// getbestblockhash every 500ms and fires OnNewBlock on a tip change.
	//
	// ZMQ mode (Node.ZMQBlock set): the ZMQ hashblock subscriber is the primary
	// notify path — it reacts the instant the node publishes a new tip. The RPC
	// poll drops to a slow fallback heartbeat (default 30s) that only broadcasts
	// if ZMQ actually misses a block. Height-based dedup keeps the two paths from
	// double-broadcasting the same block. (Height is byte-order-independent;
	// ZMQ hashblock and getbestblockhash report the tip in opposite byte orders,
	// so we must dedup by height, not by comparing the hashes.)
	usingZMQ := a.config.Node.ZMQBlock != ""

	pollInterval := 500 * time.Millisecond
	if usingZMQ {
		pollInterval = 30 * time.Second
		if a.config.Node.FallbackPollSec > 0 {
			pollInterval = time.Duration(a.config.Node.FallbackPollSec) * time.Second
		}
	}

	mon := node.NewChainMonitor(a.nodeClient, pollInterval, coinDef.GBTRules)
	mon.SetRefreshInterval(10 * time.Second)
	mon.OnNewBlock = func(tmpl *node.BlockTemplate) {
		if usingZMQ {
			// Fallback path: ZMQ is primary and advances blockHeight first.
			// applyBlockTemplate dedups by height atomically, so this only actually
			// broadcasts when ZMQ genuinely missed the block — no race, no needless
			// work restart on a tip miners are already mining.
			if a.applyBlockTemplate(tmpl, "poll-fallback") {
				a.log.Warnf("app", "poll fallback broadcast height=%d — ZMQ appears to have missed it", tmpl.Height)
			}
			return
		}
		a.applyBlockTemplate(tmpl, "poll")
	}
	mon.OnTemplateRefresh = func(tmpl *node.BlockTemplate) {
		a.svcMu.RLock()
		srv := a.stratum
		a.svcMu.RUnlock()
		if srv != nil {
			srv.RefreshBlockTemplate(tmpl)
		}
	}
	mon.SetOnError(func(err error) {
		a.log.Errorf("app", "chain monitor error: %v", err)
	})

	// ZMQ subscriber for instant block notifications (when configured). Pure Go,
	// auto-reconnects; the poll monitor above covers any gap while it's down.
	var zsub *node.ZMQSubscriber
	if usingZMQ {
		zsub = node.NewZMQSubscriber(a.config.Node.ZMQBlock)
		zsub.SetOnError(func(err error) {
			a.log.Warnf("app", "%v", err)
		})
		zsub.OnNewHash = func(hash string) {
			a.log.Infof("app", "zmq hashblock=%s — fetching template", hash)
			tmpl, err := mon.RefreshTemplate()
			if err != nil {
				a.log.Errorf("app", "zmq getblocktemplate: %v", err)
				return
			}
			a.applyBlockTemplate(tmpl, "zmq")
		}
	}

	a.svcMu.Lock()
	a.monitor = mon
	a.zmq = zsub
	a.svcMu.Unlock()
	mon.Start()
	if zsub != nil {
		zsub.Start()
		a.log.Infof("app", "zmq subscriber started: %s (poll fallback every %s)", a.config.Node.ZMQBlock, pollInterval)
	}

	if usingZMQ {
		a.log.Info("app", "stratum server started (solo mode, ZMQ + poll fallback)")
	} else {
		a.log.Info("app", "stratum server started (solo mode, poll)")
	}
	return nil
}

// applyBlockTemplate broadcasts a new-block template (clean_jobs work restart) to
// the running stratum server, records the new height, and emits the UI event.
// Shared by the ZMQ notification path and the RPC poll fallback in solo mode.
// source is a short label ("zmq", "poll", "poll-fallback") for the log line.
//
// The height check-and-set is ATOMIC (under netMu): whichever notify path reaches
// a given tip first wins and the other becomes a no-op. This closes the race where
// the poll ticks in the tiny window before ZMQ records the new height and both
// would broadcast the same block (a redundant clean_jobs restart). Returns whether
// it actually broadcast (false = tip already handled).
func (a *App) applyBlockTemplate(tmpl *node.BlockTemplate, source string) bool {
	a.netMu.Lock()
	if tmpl.Height <= a.blockHeight {
		a.netMu.Unlock()
		return false
	}
	a.blockHeight = tmpl.Height
	a.netMu.Unlock()

	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()
	if srv != nil {
		srv.NewBlockTemplate(tmpl)
	}
	a.log.Infof("app", "new block template (%s): height=%d txns=%d", source, tmpl.Height, len(tmpl.Transactions))
	a.emit("node:new-block", map[string]interface{}{
		"height": tmpl.Height,
	})
	return true
}

func (a *App) startProxy() error {
	proxyCfg := a.config.Proxy
	if proxyCfg.URL == "" {
		return fmt.Errorf("proxy URL not configured")
	}
	// Dual-pool hashrate splitting is a separate wiring: two upstream
	// connections, routed by internal/proxysplit.Router. Checked before
	// PassThrough since config.Validate() already rejects combining the two.
	if proxyCfg.Split != nil && proxyCfg.Split.Enabled {
		return a.startProxySplit()
	}
	// Per-miner pass-through is a separate wiring: each miner gets its own
	// upstream connection under its own worker identity.
	if proxyCfg.PassThrough {
		return a.startProxyPassThrough()
	}
	if proxyCfg.WorkerName == "" {
		return fmt.Errorf("proxy worker name not configured")
	}
	// GoVault's 1% dev/pool-support fee (internal/devfee) — only wired for
	// the plain single-pool path; a user's own dual-pool Split already
	// returned above, so combining Split + devfee isn't attempted here.
	if devfee.Enabled(a.config.Mining.Coin) {
		return a.startProxyWithDevFee()
	}

	password := proxyCfg.Password
	if password == "" {
		password = "x"
	}

	a.log.Infof("app", "starting stratum (proxy) → %s worker=%s", proxyCfg.URL, proxyCfg.WorkerName)

	// Connect to upstream pool
	uc := upstream.NewClient(proxyCfg.URL, proxyCfg.WorkerName, password, a.log)
	if err := uc.Connect(); err != nil {
		return fmt.Errorf("upstream connect: %w", err)
	}
	a.svcMu.Lock()
	a.upstream = uc
	a.svcMu.Unlock()

	// Create stratum server with nil nodeClient (proxy mode)
	coinDef := coin.Get(a.config.Mining.Coin)
	srv := stratum.NewServer(
		&a.config.Stratum,
		&a.config.Mining,
		&a.config.Vardiff,
		nil, // no local node
		a.log,
		coinDef,
	)

	a.svcMu.Lock()
	a.stratum = srv
	a.svcMu.Unlock()

	// Configure proxy mode on stratum server
	// Parse upstream version-rolling mask so local miners are constrained to it.
	var vMask uint32
	if uc.VersionRolling() && uc.VersionMask() != "" {
		maskBytes, err := hex.DecodeString(uc.VersionMask())
		if err == nil && len(maskBytes) == 4 {
			vMask = binary.BigEndian.Uint32(maskBytes)
		}
	}
	a.stratum.SetProxyMode(uc.Extranonce1(), uc.LocalEN2Size(), uc.PrefixBytes(), vMask)
	a.stratum.SetUpstreamDifficulty(uc.UpstreamDifficulty())

	a.wireStratumCallbacks()

	// Wire upstream → stratum job relay
	uc.OnJob = func(params *upstream.JobParams) {
		a.svcMu.RLock()
		srv := a.stratum
		a.svcMu.RUnlock()
		if srv != nil {
			srv.BroadcastUpstreamJob(params)
		}
		a.updateNetworkDiffFromNBits(params.NBits)
		if params.CleanJobs {
			a.netMu.Lock()
			a.blockHeight++
			h := a.blockHeight
			a.netMu.Unlock()
			a.emit("node:new-block", map[string]interface{}{
				"height": h,
			})
		}
	}

	uc.OnDifficulty = func(diff float64) {
		a.svcMu.RLock()
		srv := a.stratum
		a.svcMu.RUnlock()
		if srv != nil {
			srv.SetUpstreamDifficulty(diff)
			sessions := srv.GetSessions()
			for _, s := range sessions {
				a.log.Infof("proxy", "[DIFF-CMP] upstream=%.4f miner=%s localVardiff=%.4f", diff, s.WorkerName, s.CurrentDiff)
			}
		}
	}

	uc.OnDisconnect = func(err error) {
		a.log.Errorf("app", "upstream disconnected: %v (reconnecting...)", err)
	}

	uc.OnReconnect = func() {
		// Upstream assigned a new EN1 — update stratum server and kick
		// all miners so they reconnect with new EN1-based sessions.
		var vMask uint32
		if uc.VersionRolling() && uc.VersionMask() != "" {
			maskBytes, _ := hex.DecodeString(uc.VersionMask())
			if len(maskBytes) == 4 {
				vMask = binary.BigEndian.Uint32(maskBytes)
			}
		}
		a.svcMu.RLock()
		srv := a.stratum
		a.svcMu.RUnlock()
		if srv != nil {
			srv.UpdateProxyState(uc.Extranonce1(), uc.LocalEN2Size(), uc.PrefixBytes(), vMask)
			srv.SetUpstreamDifficulty(uc.UpstreamDifficulty())
		}
	}

	// Wire share forwarding: stratum → upstream
	a.stratum.OnShareForward = func(workerName, jobID, fullEN2, ntime, nonce, versionBits string) (bool, string) {
		return uc.SubmitShare(workerName, jobID, fullEN2, ntime, nonce, versionBits)
	}

	if err := a.stratum.Start(); err != nil {
		uc.Stop()
		a.svcMu.Lock()
		a.upstream = nil
		a.svcMu.Unlock()
		return err
	}

	// Replay any job notification received during the Connect() handshake
	// (before OnJob was wired). Without this, the first job is lost and
	// miners sit idle until the next upstream notification.
	if earlyJob := uc.DrainEarlyJob(); earlyJob != nil {
		a.log.Infof("app", "replaying early upstream job %s", earlyJob.JobID)
		a.stratum.BroadcastUpstreamJob(earlyJob)
		a.updateNetworkDiffFromNBits(earlyJob.NBits)
		if earlyJob.CleanJobs {
			a.netMu.Lock()
			a.blockHeight++
			a.netMu.Unlock()
		}
	}

	// Seed initial network diff from nBits if we already have a job
	if nbits := uc.LastNBits(); nbits != "" {
		a.updateNetworkDiffFromNBits(nbits)
	}

	a.log.Info("app", "stratum server started (proxy mode)")
	return nil
}

// startProxyWithDevFee runs ordinary single-pool "proxy" mode with GoVault's
// 1% dev/pool-support fee (see internal/devfee's doc comment) time-sliced in
// via the SAME mechanism dual-pool hashrate splitting already uses
// (internal/proxysplit.Router): a second connection to the user's own pool
// URL, authorized under devfee.Address[coin] instead of the user's own
// worker, gets ~1% of jobs via the router's existing weighted-random
// per-job pool selection — no new switching logic, just a second
// upstream.Client and a 99/1 Router instead of a single raw client. Only
// reached from startProxy when devfee.Enabled is true for the configured
// coin (so a coin with no configured fee address behaves exactly as before).
func (a *App) startProxyWithDevFee() error {
	proxyCfg := a.config.Proxy
	password := proxyCfg.Password
	if password == "" {
		password = "x"
	}
	feeAddr := devfee.Address[a.config.Mining.Coin]

	a.log.Infof("app", "starting stratum (proxy) → %s worker=%s + %d%% dev/pool-support fee → %s",
		proxyCfg.URL, proxyCfg.WorkerName, devfee.PercentWhole, feeAddr)

	clientUser := upstream.NewClient(proxyCfg.URL, proxyCfg.WorkerName, password, a.log)
	if err := clientUser.Connect(); err != nil {
		return fmt.Errorf("upstream connect: %w", err)
	}
	clientFee := upstream.NewClient(proxyCfg.URL, feeAddr+".govault-devfee", "x", a.log)
	if err := clientFee.Connect(); err != nil {
		clientUser.Stop()
		return fmt.Errorf("devfee upstream connect: %w", err)
	}

	coinDef := coin.Get(a.config.Mining.Coin)
	srv := stratum.NewServer(
		&a.config.Stratum,
		&a.config.Mining,
		&a.config.Vardiff,
		nil, // no local node
		a.log,
		coinDef,
	)

	router := proxysplit.NewRouter(a.log, srv, 100-devfee.PercentWhole, clientUser, clientFee)
	if err := router.Start(proxysplit.LabelA); err != nil {
		clientUser.Stop()
		clientFee.Stop()
		return fmt.Errorf("start devfee router: %w", err)
	}

	a.svcMu.Lock()
	a.stratum = srv
	a.proxyRouter = router
	a.svcMu.Unlock()

	a.wireStratumCallbacks()

	router.OnBroadcastJob = func(label string, params *upstream.JobParams) {
		a.updateNetworkDiffFromNBits(params.NBits)
		if params.CleanJobs {
			a.netMu.Lock()
			a.blockHeight++
			h := a.blockHeight
			a.netMu.Unlock()
			a.emit("node:new-block", map[string]interface{}{
				"height": h,
			})
		}
	}

	a.stratum.OnShareForward = router.SubmitShare

	if err := a.stratum.Start(); err != nil {
		router.Stop()
		a.svcMu.Lock()
		a.stratum = nil
		a.proxyRouter = nil
		a.svcMu.Unlock()
		return err
	}

	a.log.Info("app", "stratum server started (proxy mode + devfee)")
	return nil
}

// startSV2Proxy runs "sv2proxy" mode (config.SV2Proxy): a local ASIC still
// speaks plain V1 to GoVault exactly like ordinary "proxy" mode, but
// GoVault's own upstream connection speaks SV2 Mining Protocol instead of
// V1 — e.g. asicpool's "SV2 Sovereign" feature. See
// internal/sv2proxy.Wire's doc comment for how the local V1 proxy
// machinery gets reused unchanged; this function is the live-app
// counterpart of the manual cross-check scripts that already proved this
// path works against a real pool (see internal/sv2/docs/SV2_JDC_NOTES.md).
//
// When config.SV2Proxy.JD.Enabled is also set, startJDLifecycle takes over
// supplying this channel's jobs (declared by GoVault itself and redeemed via
// SetCustomMiningJob) instead of just mining whatever the pool broadcasts
// over the plain Mining Protocol stream — see jd.go.
func (a *App) startSV2Proxy() error {
	sv2Cfg := a.config.SV2Proxy
	if sv2Cfg.Address == "" || sv2Cfg.AuthorityPubkey == "" || sv2Cfg.PayoutAddress == "" {
		return fmt.Errorf("sv2proxy mode is missing required configuration (address/authorityPubkey/payoutAddress)")
	}

	pubX, err := sv2.DecodeAuthorityPubkeyBase58(sv2Cfg.AuthorityPubkey)
	if err != nil {
		return fmt.Errorf("decode pool authority pubkey: %w", err)
	}

	userIdentity := sv2Cfg.PayoutAddress
	if sv2Cfg.WorkerName != "" {
		userIdentity = sv2Cfg.PayoutAddress + "." + sv2Cfg.WorkerName
	}

	a.log.Infof("app", "starting stratum (sv2proxy) → %s identity=%s", sv2Cfg.Address, userIdentity)

	client, err := sv2.Connect(sv2.Config{
		Address: sv2Cfg.Address, AuthorityPubkeyX: pubX,
		UserIdentity: userIdentity, NominalHashRate: 1e9,
		Vendor: "TheVault", HardwareVersion: "v1.01", Firmware: "SV2", DeviceID: "govault",
	})
	if err != nil {
		return fmt.Errorf("sv2 connect: %w", err)
	}
	if err := client.OpenChannel(); err != nil {
		client.Close()
		return fmt.Errorf("sv2 open channel: %w", err)
	}

	a.svcMu.Lock()
	a.sv2Client = client
	a.svcMu.Unlock()

	// Local V1 server, nil nodeClient — same shape as ordinary "proxy" mode:
	// GoVault has no local node in this mode, the upstream SV2 connection is
	// the only source of work and the only place shares get validated for
	// real (locally it's just a sanity gate before forwarding).
	coinDef := coin.Get(a.config.Mining.Coin)
	srv := stratum.NewServer(
		&a.config.Stratum,
		&a.config.Mining,
		&a.config.Vardiff,
		nil,
		a.log,
		coinDef,
	)
	a.svcMu.Lock()
	a.stratum = srv
	a.svcMu.Unlock()

	proxyPrefixBytes := -1 // unset -> sv2proxy.Wire's own default (1, multi-miner sharing)
	if sv2Cfg.PrefixBytes != nil {
		proxyPrefixBytes = *sv2Cfg.PrefixBytes
	}
	if err := sv2proxy.Wire(srv, client, proxyPrefixBytes); err != nil {
		client.Close()
		a.svcMu.Lock()
		a.sv2Client = nil
		a.svcMu.Unlock()
		return fmt.Errorf("sv2proxy wire: %w", err)
	}

	a.wireStratumCallbacks()

	if err := a.stratum.Start(); err != nil {
		client.Close()
		a.svcMu.Lock()
		a.sv2Client = nil
		a.svcMu.Unlock()
		return err
	}

	if sv2Cfg.JD != nil && sv2Cfg.JD.Enabled {
		if err := a.startJDLifecycle(sv2Cfg, client, pubX, userIdentity); err != nil {
			// JD was explicitly asked for — a silent fall-back to
			// Mining-Protocol-only would hide a real misconfiguration, so
			// this tears the whole connection down rather than leaving the
			// operator thinking JD is active when it isn't.
			a.stratum.Stop()
			client.Close()
			a.svcMu.Lock()
			a.sv2Client = nil
			a.stratum = nil
			a.svcMu.Unlock()
			return fmt.Errorf("sv2 JD: %w", err)
		}
	}

	a.log.Info("app", "stratum server started (sv2proxy mode)")
	return nil
}

// startProxySplit runs dual-pool hashrate splitting (config.Proxy.Split):
// Pool A is the top-level URL/WorkerName/Password fields, Pool B is
// Split.PoolB. Both upstream connections are routed by proxysplit.Router,
// which decides automatically (weighted by Split.SplitPercentA) which pool's
// job is "active" at any moment and fails over instantly if either
// disconnects — all without ever reconnecting a connected miner. See
// internal/proxysplit for the mechanism.
func (a *App) startProxySplit() error {
	proxyCfg := a.config.Proxy
	split := proxyCfg.Split
	if proxyCfg.WorkerName == "" || split.PoolB.WorkerName == "" {
		return fmt.Errorf("hashrate splitting requires a worker name for both pools")
	}

	pwA := proxyCfg.Password
	if pwA == "" {
		pwA = "x"
	}
	pwB := split.PoolB.Password
	if pwB == "" {
		pwB = "x"
	}

	a.log.Infof("app", "starting stratum (split proxy) → A=%s worker=%s | B=%s worker=%s split=%d%%/%d%%",
		proxyCfg.URL, proxyCfg.WorkerName, split.PoolB.URL, split.PoolB.WorkerName,
		split.SplitPercentA, 100-split.SplitPercentA)

	clientA := upstream.NewClient(proxyCfg.URL, proxyCfg.WorkerName, pwA, a.log)
	if err := clientA.Connect(); err != nil {
		return fmt.Errorf("pool A connect: %w", err)
	}
	clientB := upstream.NewClient(split.PoolB.URL, split.PoolB.WorkerName, pwB, a.log)
	if err := clientB.Connect(); err != nil {
		clientA.Stop()
		return fmt.Errorf("pool B connect: %w", err)
	}

	coinDef := coin.Get(a.config.Mining.Coin)
	srv := stratum.NewServer(
		&a.config.Stratum,
		&a.config.Mining,
		&a.config.Vardiff,
		nil, // no local node
		a.log,
		coinDef,
	)

	router := proxysplit.NewRouter(a.log, srv, split.SplitPercentA, clientA, clientB)
	if err := router.Start(proxysplit.LabelA); err != nil {
		clientA.Stop()
		clientB.Stop()
		return fmt.Errorf("start split router: %w", err)
	}

	a.svcMu.Lock()
	a.stratum = srv
	a.proxyRouter = router
	a.svcMu.Unlock()

	a.wireStratumCallbacks()

	// Network-diff/block-height bookkeeping, mirroring the single-pool
	// path's uc.OnJob — but only for jobs the router actually broadcasts.
	router.OnBroadcastJob = func(label string, params *upstream.JobParams) {
		a.updateNetworkDiffFromNBits(params.NBits)
		if params.CleanJobs {
			a.netMu.Lock()
			a.blockHeight++
			h := a.blockHeight
			a.netMu.Unlock()
			a.emit("node:new-block", map[string]interface{}{
				"height": h,
			})
		}
	}

	a.stratum.OnShareForward = router.SubmitShare

	if err := a.stratum.Start(); err != nil {
		router.Stop()
		a.svcMu.Lock()
		a.stratum = nil
		a.proxyRouter = nil
		a.svcMu.Unlock()
		return err
	}

	a.log.Info("app", "stratum server started (split proxy mode)")
	return nil
}

// startProxyPassThrough runs true per-miner pass-through: each connecting miner
// gets its OWN upstream connection authorized with the miner's own worker name,
// so the pool sees every device separately and vardiffs each. Contrast startProxy
// (shared), where all miners are aggregated under one pool worker. Gated by
// Proxy.PassThrough. Ported from the edge-node/relay engines so the desktop app
// and the headless build share one implementation.
func (a *App) startProxyPassThrough() error {
	p := a.config.Proxy
	pw := p.Password
	if pw == "" {
		pw = "x"
	}
	a.log.Infof("app", "starting stratum (proxy, pass-through) → %s (per-miner worker identity)", p.URL)

	coinDef := coin.Get(a.config.Mining.Coin)
	srv := stratum.NewServer(&a.config.Stratum, &a.config.Mining, &a.config.Vardiff, nil, a.log, coinDef)
	a.svcMu.Lock()
	a.stratum = srv
	a.svcMu.Unlock()

	// 0 = default version mask (1fffe000); each per-miner upstream negotiates its
	// own rolling mask on connect.
	srv.SetPerMinerMode(0)

	// OnMinerSubscribe: open the miner's dedicated upstream and subscribe (no auth
	// yet) so the POOL's real extranonce1/size land in the miner's subscribe reply
	// — this is what makes set_extranonce-blind firmware work in pass-through.
	srv.OnMinerSubscribe = func(session *stratum.Session) (*upstream.Client, error) {
		uc := upstream.NewClient(p.URL, p.WorkerName, pw, a.log)
		if err := uc.ConnectNoAuth(); err != nil {
			return nil, fmt.Errorf("upstream subscribe: %w", err)
		}
		return uc, nil
	}

	// OnMinerAuthorizeUpstream: authorize the miner's upstream as <wallet>.<worker>
	// so the pool credits the configured wallet AND tracks each device separately,
	// without the wallet needing to be baked into each miner's config. A worker
	// that's already wallet-qualified passes through unchanged.
	srv.OnMinerAuthorizeUpstream = func(session *stratum.Session, worker, password string) (bool, error) {
		uc := session.DedicatedUpstream()
		if uc == nil {
			return false, fmt.Errorf("no dedicated upstream")
		}
		upWorker := worker
		if wallet := p.WorkerName; wallet != "" && !strings.HasPrefix(worker, wallet) {
			sub := strings.TrimSpace(worker)
			if sub == "" {
				sub = "0"
			}
			upWorker = wallet + "." + sub
		}
		wpass := password
		if wpass == "" {
			wpass = pw
		}
		ok, err := uc.AuthorizeWorker(upWorker, wpass)
		if err == nil && ok {
			a.log.Infof("proxy", "miner %s → upstream worker %s (en1=%s en2=%d)",
				worker, upWorker, uc.Extranonce1(), uc.LocalEN2Size())
		}
		return ok, err
	}

	// Per-miner jobs are handled inside each session, so network diff/height come
	// from this server-level hook rather than a single shared upstream's OnJob.
	srv.OnUpstreamJobInfo = func(nbits, coinbase1 string, cleanJobs bool) {
		a.updateNetworkDiffFromNBits(nbits)
		if cleanJobs {
			a.netMu.Lock()
			a.blockHeight++
			h := a.blockHeight
			a.netMu.Unlock()
			a.emit("node:new-block", map[string]interface{}{"height": h})
		}
	}

	a.wireStratumCallbacks()

	if err := a.stratum.Start(); err != nil {
		return err
	}
	a.log.Info("app", "stratum server started (proxy pass-through mode)")
	return nil
}

// wireStratumCallbacks sets up callbacks shared by both solo and proxy modes.
func (a *App) wireStratumCallbacks() {
	a.stratum.OnMinerConnected = func(info stratum.MinerInfo) {
		a.registry.Register(miner.MinerInfo{
			ID:          info.ID,
			WorkerName:  info.WorkerName,
			UserAgent:   info.UserAgent,
			IPAddress:   info.IPAddress,
			ConnectedAt: info.ConnectedAt,
			CurrentDiff: info.CurrentDiff,
		})
		if a.db != nil {
			a.db.UpsertMinerSession(database.MinerSessionEntry{
				SessionID:   info.ID,
				Worker:      info.WorkerName,
				IPAddress:   info.IPAddress,
				ConnectedAt: info.ConnectedAt.Unix(),
			})
		}
		a.emit("stratum:miner-connected", info)
	}

	a.stratum.OnMinerDisconnected = func(id string) {
		a.registry.Unregister(id)
		a.stats.EvictSession(id)
		if a.db != nil {
			a.db.DisconnectMiner(id, time.Now().Unix())
		}
		a.emit("stratum:miner-disconnected", map[string]string{"id": id})
	}

	a.stratum.OnShareAccepted = func(minerID string, sessionDiff, actualDiff float64, nonce, header, hash string) {
		a.registry.RecordShare(minerID, actualDiff, true)
		a.stats.RecordShare(minerID, sessionDiff, true)
		a.stats.RecordBestDifficulty(actualDiff)
		if a.buffer != nil {
			a.buffer.AddShare(database.ShareEntry{
				Timestamp:   time.Now().Unix(),
				MinerID:     minerID,
				Difficulty:  actualDiff,
				SessionDiff: sessionDiff,
				Accepted:    true,
			})
		}

		workerName := ""
		if info := a.registry.Get(minerID); info != nil {
			workerName = info.WorkerName
		}
		now := time.Now().UnixMilli()

		a.shareMu.Lock()
		a.shareBars = append(a.shareBars, ShareBarPoint{Time: now, Difficulty: actualDiff})
		if len(a.shareBars) > recentShareBarCount {
			a.shareBars = a.shareBars[len(a.shareBars)-recentShareBarCount:]
		}
		a.lastShare = &LastShareInfo{
			Header:     header,
			Nonce:      nonce,
			Hash:       hash,
			Difficulty: actualDiff,
			Time:       now,
			Worker:     workerName,
		}
		a.shareMu.Unlock()

		a.emit("stratum:share-accepted", map[string]interface{}{
			"minerId":    minerID,
			"difficulty": actualDiff,
			"nonce":      nonce,
			"header":     header,
			"hash":       hash,
			"worker":     workerName,
			"time":       now,
		})
	}

	a.stratum.OnShareRejected = func(minerID string, reason string) {
		a.registry.RecordShare(minerID, 0, false)
		a.stats.RecordShare(minerID, 0, false)
		if a.buffer != nil {
			a.buffer.AddShare(database.ShareEntry{
				Timestamp:    time.Now().Unix(),
				MinerID:      minerID,
				Accepted:     false,
				RejectReason: reason,
			})
		}
		a.emit("stratum:share-rejected", map[string]interface{}{
			"minerId": minerID,
			"reason":  reason,
		})
	}

	a.stratum.OnBlockFound = func(hash string, height int64, accepted bool) {
		if accepted {
			a.stats.RecordBlock()
			if a.db != nil {
				a.db.InsertBlock(database.BlockEntry{
					Timestamp: time.Now().Unix(),
					Height:    height,
					Hash:      hash,
				})
			}
			a.emit("stratum:block-found", map[string]interface{}{
				"hash":   hash,
				"height": height,
			})
			a.log.Infof("app", "BLOCK ACCEPTED! Hash: %s Height: %d", hash, height)
		} else {
			a.log.Warnf("app", "Block candidate rejected. Hash: %s Height: %d", hash, height)
		}
	}

	a.stratum.LookupWorkerDiff = func(workerName string) float64 {
		if a.db != nil {
			diff, _ := a.db.GetWorkerDiff(workerName)
			return diff
		}
		return 0
	}
	a.stratum.OnDiffChanged = func(workerName string, diff float64) {
		if a.db != nil && workerName != "" {
			a.db.SaveWorkerDiff(workerName, diff)
		}
	}
}

func (a *App) StopStratum() error {
	// Grab and nil pointers under lock; stop outside lock to avoid
	// holding svcMu during blocking I/O in Stop().
	a.svcMu.Lock()
	uc := a.upstream
	a.upstream = nil
	router := a.proxyRouter
	a.proxyRouter = nil
	sv2c := a.sv2Client
	a.sv2Client = nil
	jdc := a.jdClient
	a.jdClient = nil
	mon := a.monitor
	a.monitor = nil
	zsub := a.zmq
	a.zmq = nil
	srv := a.stratum
	a.svcMu.Unlock()

	if uc != nil {
		uc.Stop()
	}
	if router != nil {
		router.Stop()
	}
	if sv2c != nil {
		sv2c.Close()
	}
	if jdc != nil {
		jdc.Close()
	}
	if zsub != nil {
		zsub.Stop()
	}
	if mon != nil {
		mon.Stop()
	}
	if srv != nil {
		srv.Stop()
	}

	// Clear stale state so restart doesn't misattribute hashrate.
	a.stats.ClearShareRecords()
	a.registry.Clear()

	a.log.Info("app", "stratum server stopped")
	return nil
}

func (a *App) IsStratumRunning() bool {
	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()
	return srv != nil && srv.IsRunning()
}

// === Dashboard ===

func (a *App) GetDashboardStats() miner.DashboardStats {
	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()

	activeMiners := 0
	if srv != nil {
		activeMiners = srv.SessionCount()
	}

	a.netMu.RLock()
	netDiff := a.networkDiff
	netHash := a.networkHashrate
	height := a.blockHeight
	a.netMu.RUnlock()

	ds := a.stats.GetDashboardStats(
		activeMiners,
		netDiff,
		netHash,
		height,
		srv != nil && srv.IsRunning(),
	)

	ds.MiningMode = a.config.MiningMode
	ds.CoinID = a.config.Mining.Coin
	ds.CoinSymbol = coin.Get(a.config.Mining.Coin).Symbol
	if srv != nil {
		ds.StratumUptimeSec = srv.UptimeSeconds()
	}
	if srv != nil && srv.IsProxyMode() {
		diag := srv.GetProxyDiagnostics()
		ds.UpstreamDiff = diag.UpstreamDiff
		ds.ProxySharesFwd = diag.SharesFwd
		ds.ProxySharesAccepted = diag.SharesAccepted
		ds.ProxySharesRejected = diag.SharesRejected
		ds.PoolPingMs = srv.AvgUpstreamLatencyMs()
	}

	a.svcMu.RLock()
	router := a.proxyRouter
	a.svcMu.RUnlock()
	if router != nil {
		st := router.Status()
		ds.Split = true
		ds.ActivePool = st.ActivePool
		ds.SplitPercentA = st.SplitPercentA
		ds.PoolAHealthy = st.HealthyA
		ds.PoolBHealthy = st.HealthyB
		ds.SharesFwdA = st.SharesFwdA
		ds.SharesFwdB = st.SharesFwdB
		if cA := router.Client(proxysplit.LabelA); cA != nil {
			ds.PoolADiff = cA.UpstreamDifficulty()
		}
		if cB := router.Client(proxysplit.LabelB); cB != nil {
			ds.PoolBDiff = cB.UpstreamDifficulty()
		}
		if nd, ok := networkDiffFromNBits(st.NBitsA); ok {
			ds.NetworkDiffA = nd
		}
		if nd, ok := networkDiffFromNBits(st.NBitsB); ok {
			ds.NetworkDiffB = nd
		}
	}

	return ds
}

func (a *App) GetHashrateHistory(period string) []miner.HashratePoint {
	return a.stats.GetHashrateHistory(period)
}

// GetMinerHashrateHistory returns per-miner hashrate sparkline data (1h window, 2min buckets).
func (a *App) GetMinerHashrateHistory(minerID string) []miner.HashratePoint {
	if a.db == nil {
		return nil
	}
	since := time.Now().Add(-1 * time.Hour).Unix()
	entries, err := a.db.MinerHashrateHistory(minerID, since, 120) // 2-minute buckets
	if err != nil {
		if a.log != nil {
			a.log.Errorf("app", "miner hashrate history: %v", err)
		}
		return nil
	}
	points := make([]miner.HashratePoint, len(entries))
	for i, e := range entries {
		points[i] = miner.HashratePoint{
			Timestamp: e.Timestamp,
			Hashrate:  e.Hashrate,
		}
	}
	return points
}

// ClearRejectedShares removes all rejected share records from the database
// and resets the in-memory rejected counter.
func (a *App) ClearRejectedShares() (int64, error) {
	a.stats.ResetRejected()
	if a.db != nil {
		n, err := a.db.ClearRejectedShares()
		if err != nil {
			return 0, err
		}
		if a.log != nil {
			a.log.Infof("app", "cleared %d rejected shares from database", n)
		}
		return n, nil
	}
	return 0, nil
}

// === Miners ===

func (a *App) GetMiners() []miner.MinerInfo {
	miners := a.registry.GetAll()

	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()

	// Get live session data for current difficulty
	var liveSessions map[string]stratum.MinerInfo
	if srv != nil && srv.IsRunning() {
		sessions := srv.GetSessions()
		liveSessions = make(map[string]stratum.MinerInfo, len(sessions))
		for _, s := range sessions {
			liveSessions[s.ID] = s
		}
	}

	for i := range miners {
		miners[i].Hashrate = a.stats.EstimateMinerHashrate(miners[i].ID)
		if live, ok := liveSessions[miners[i].ID]; ok {
			miners[i].CurrentDiff = live.CurrentDiff
		}
	}
	return miners
}

// GetFleetOverview returns aggregated stats for the Miners page fleet overview.
func (a *App) GetFleetOverview() FleetOverview {
	dash := a.GetDashboardStats()
	overview := FleetOverview{
		TotalHashrate:   dash.TotalHashrate,
		BlockChance:     dash.BlockChance,
		ElectricityCost: a.config.App.ElectricityCost,
	}

	// Collect unique miner IPs from active sessions
	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()

	var ips []string
	if srv != nil && srv.IsRunning() {
		seen := make(map[string]bool)
		for _, s := range srv.GetSessions() {
			host, _, err := net.SplitHostPort(s.IPAddress)
			if err != nil {
				host = s.IPAddress
			}
			if !seen[host] {
				seen[host] = true
				ips = append(ips, host)
			}
		}
	}

	// Query fleet power with 30s cache
	a.fleetPowerMu.Lock()
	if time.Since(a.fleetPowerTime) > 30*time.Second {
		a.fleetPowerMu.Unlock()
		// Query outside mutex
		power := a.discovery.QueryFleetPower(ips)
		a.fleetPowerMu.Lock()
		// Double-check: only update if still stale
		if time.Since(a.fleetPowerTime) > 30*time.Second {
			a.fleetPowerCache = power
			a.fleetPowerTime = time.Now()
		}
	}
	power := a.fleetPowerCache
	a.fleetPowerMu.Unlock()

	overview.TotalWatts = power.TotalWatts
	overview.PowerResponded = power.Responded
	overview.PowerQueried = power.Queried

	// Daily cost: watts * 24h / 1000 * $/kWh
	if power.TotalWatts > 0 && overview.ElectricityCost > 0 {
		overview.DailyCost = (power.TotalWatts * 24 / 1000) * overview.ElectricityCost
	}

	// Efficiency: J/TH = watts / (hashrate in TH/s)
	if power.TotalWatts > 0 && dash.TotalHashrate > 0 {
		thPerSec := dash.TotalHashrate / 1e12
		if thPerSec > 0 {
			overview.Efficiency = power.TotalWatts / thPerSec
		}
	}

	return overview
}

// === Node ===

// DetectNode probes the local machine for a running node matching the given coin.
// Tries saved credentials, cookie auth, config file auth, and default credentials.
func (a *App) DetectNode(coinID string) map[string]interface{} {
	if a.log != nil {
		a.log.Infof("app", "detecting local node for coin: %s", coinID)
	}

	// Pass saved credentials so detection can verify the existing config first
	savedHost := a.config.Node.Host
	savedPort := a.config.Node.Port
	savedUser := a.config.Node.Username
	savedPass := a.config.Node.Password

	result := node.DetectLocalNode(coinID, savedHost, savedPort, savedUser, savedPass)
	if a.log != nil {
		if result.Found {
			a.log.Infof("app", "detected node: %s on %s:%d (auth: %s)", result.NodeVersion, result.Host, result.Port, result.AuthMethod)
		} else {
			for _, t := range result.Tried {
				a.log.Info("app", "detect: "+t)
			}
			a.log.Info("app", "no local node detected")
		}
	}
	return map[string]interface{}{
		"found":       result.Found,
		"host":        result.Host,
		"port":        result.Port,
		"username":    result.Username,
		"password":    result.Password,
		"authMethod":  result.AuthMethod,
		"nodeVersion": result.NodeVersion,
		"chain":       result.Chain,
		"blockHeight": result.BlockHeight,
		"syncPercent": result.SyncPercent,
		"tried":       result.Tried,
	}
}

func (a *App) TestNodeConnection(host string, port int, username, password string, useSSL bool) (map[string]interface{}, error) {
	client := node.NewQuickClient(host, port, username, password, useSSL)
	if err := client.Ping(); err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}

	info, err := client.GetBlockchainInfo()
	if err != nil {
		return nil, fmt.Errorf("get blockchain info: %w", err)
	}

	return map[string]interface{}{
		"connected":   true,
		"chain":       info.Chain,
		"blocks":      info.Blocks,
		"headers":     info.Headers,
		"difficulty":  info.Difficulty,
		"syncPercent": info.VerificationProgress * 100,
		"pruned":      info.Pruned,
	}, nil
}

func (a *App) GetNodeStatus() map[string]interface{} {
	connected := a.nodeClient.IsConnected()

	a.netMu.RLock()
	height := a.blockHeight
	netDiff := a.networkDiff
	netHash := a.networkHashrate
	a.netMu.RUnlock()

	result := map[string]interface{}{
		"connected":         connected,
		"blockHeight":       height,
		"networkDifficulty": netDiff,
		"networkHashrate":   netHash,
	}

	if connected {
		// Use a quick client (8s timeout, 1 retry) so GetNodeStatus never
		// blocks the Wails UI thread for more than ~16s in the worst case.
		quick := node.NewQuickClient(
			a.config.Node.Host, a.config.Node.Port,
			a.config.Node.Username, a.config.Node.Password,
			a.config.Node.UseSSL,
		)
		if info, err := quick.GetBlockchainInfo(); err == nil {
			result["chain"] = info.Chain
			result["blocks"] = info.Blocks
			result["headers"] = info.Headers
			result["syncPercent"] = info.VerificationProgress * 100
			result["syncing"] = info.InitialBlockDownload
		}
		if netInfo, err := quick.GetNetworkInfo(); err == nil {
			result["nodeVersion"] = netInfo.SubVersion
			result["connections"] = netInfo.Connections
		}
	}

	return result
}

// ConnectNode performs a quick connectivity check and returns node status.
// Uses a short timeout for fast interactive feedback.
func (a *App) ConnectNode() (map[string]interface{}, error) {
	quick := node.NewQuickClient(
		a.config.Node.Host,
		a.config.Node.Port,
		a.config.Node.Username,
		a.config.Node.Password,
		a.config.Node.UseSSL,
	)
	if err := quick.Ping(); err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}

	info, err := quick.GetBlockchainInfo()
	if err != nil {
		return nil, fmt.Errorf("get blockchain info: %w", err)
	}

	result := map[string]interface{}{
		"connected":         true,
		"chain":             info.Chain,
		"blocks":            info.Blocks,
		"headers":           info.Headers,
		"networkDifficulty": info.Difficulty,
		"syncPercent":       info.VerificationProgress * 100,
		"syncing":           info.InitialBlockDownload,
	}

	if netInfo, err := quick.GetNetworkInfo(); err == nil {
		result["nodeVersion"] = netInfo.SubVersion
		result["connections"] = netInfo.Connections
	}

	// Update main client state in background
	go func() {
		a.nodeClient.Ping()
		a.refreshNodeInfo()
	}()

	return result, nil
}

// === Config ===

func (a *App) GetConfig() *config.Config {
	return a.config
}

func (a *App) UpdateConfig(newCfg *config.Config) error {
	if err := newCfg.Validate(); err != nil {
		return err
	}

	// Check if coin changed — requires stratum restart
	coinChanged := a.config.Mining.Coin != newCfg.Mining.Coin

	// If node settings changed, recreate client
	oldNode := a.config.Node
	if err := a.config.Update(newCfg); err != nil {
		return err
	}

	if oldNode.Host != newCfg.Node.Host || oldNode.Port != newCfg.Node.Port ||
		oldNode.Username != newCfg.Node.Username || oldNode.Password != newCfg.Node.Password ||
		oldNode.UseSSL != newCfg.Node.UseSSL {
		a.nodeClient.Close() // release idle HTTP connections from old client
		a.nodeClient = node.NewClient(
			newCfg.Node.Host,
			newCfg.Node.Port,
			newCfg.Node.Username,
			newCfg.Node.Password,
			newCfg.Node.UseSSL,
		)
	}

	// If coin changed and stratum is running, stop it (requires restart with new coin params)
	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()
	if coinChanged && srv != nil && srv.IsRunning() {
		a.log.Infof("app", "coin changed to %s, stopping stratum server for restart", newCfg.Mining.Coin)
		a.StopStratum()
	} else if srv != nil && srv.IsRunning() {
		// Update payout address in stratum server
		srv.UpdatePayoutAddress(newCfg.Mining.PayoutAddress)
	}

	// Update log level
	if a.log != nil {
		a.log.SetLevel(newCfg.App.LogLevel)
	}

	return nil
}

func (a *App) ValidateAddress(addr string, coinID string) map[string]interface{} {
	result := map[string]interface{}{
		"address": addr,
		"valid":   false,
	}

	if len(addr) < 10 {
		return result
	}

	// Use provided coin ID, or fall back to config
	selectedCoin := a.config.Mining.Coin
	if coinID != "" {
		selectedCoin = coinID
	}

	coinDef := coin.Get(selectedCoin)
	valid, addrType := coin.ValidateAddress(coinDef, addr)
	if valid {
		result["valid"] = true
		result["type"] = addrType
		result["coin"] = coinDef.Symbol
	}

	return result
}

// GetCoinList returns metadata for all supported coins (for frontend dropdown).
func (a *App) GetCoinList() []map[string]interface{} {
	var list []map[string]interface{}
	for _, id := range coin.List() {
		c := coin.Get(id)
		list = append(list, map[string]interface{}{
			"id":             c.CoinID,
			"name":           c.Name,
			"symbol":         c.Symbol,
			"defaultRPCPort": c.DefaultRPCPort,
			"defaultRPCUser": c.DefaultRPCUsername,
			"segwit":         c.SegWit,
		})
	}
	return list
}

// === Discovery ===

func (a *App) ScanForMiners() []miner.DiscoveredMiner {
	a.log.Info("discovery", "starting network scan for miners")
	results := a.discovery.ScanSubnet()
	a.log.Infof("discovery", "found %d miners on network", len(results))
	return results
}

func (a *App) ConfigureMiner(ip string) error {
	localIP := miner.GetLocalIP()
	stratumURL := localIP
	stratumPort := a.config.Stratum.Port
	stratumUser := a.config.Mining.PayoutAddress

	return a.discovery.ConfigureMiner(ip, stratumURL, stratumPort, stratumUser)
}

// ReconnectMiners nudges disconnected AxeOS miners by PATCHing their
// stratum settings via HTTP, causing them to reconnect immediately.
func (a *App) ReconnectMiners() map[string]interface{} {
	if !a.IsStratumRunning() {
		return map[string]interface{}{
			"error": "stratum server is not running",
		}
	}

	if a.db == nil {
		return map[string]interface{}{
			"error": "database not available",
		}
	}

	// Get IPs that connected in the last 24h
	recentIPs, err := a.db.RecentMinerIPs()
	if err != nil {
		a.log.Errorf("app", "ReconnectMiners: failed to get recent IPs: %v", err)
		return map[string]interface{}{
			"error": fmt.Sprintf("failed to get recent miners: %v", err),
		}
	}

	// Build set of currently-connected IPs (strip port from session IP)
	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()

	connectedIPs := make(map[string]bool)
	if srv != nil {
		for _, s := range srv.GetSessions() {
			host, _, err := net.SplitHostPort(s.IPAddress)
			if err != nil {
				host = s.IPAddress // fallback if no port
			}
			connectedIPs[host] = true
		}
	}

	// Filter to only disconnected IPs
	var targets []string
	for _, ip := range recentIPs {
		if !connectedIPs[ip] {
			targets = append(targets, ip)
		}
	}

	if len(targets) == 0 {
		return map[string]interface{}{
			"attempted": 0,
			"success":   0,
			"message":   "all recent miners are already connected",
		}
	}

	// PATCH each disconnected miner concurrently
	localIP := miner.GetLocalIP()
	stratumPort := a.config.Stratum.Port
	stratumUser := a.config.Mining.PayoutAddress

	var mu sync.Mutex
	var wg sync.WaitGroup
	success := 0

	for _, ip := range targets {
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			if err := a.discovery.ConfigureMiner(ip, localIP, stratumPort, stratumUser); err == nil {
				mu.Lock()
				success++
				mu.Unlock()
				a.log.Infof("app", "reconnect nudge sent to %s", ip)
			}
		}(ip)
	}
	wg.Wait()

	a.log.Infof("app", "reconnect miners: %d/%d succeeded", success, len(targets))

	return map[string]interface{}{
		"attempted": len(targets),
		"success":   success,
	}
}

func (a *App) GetStratumURL() string {
	localIP := miner.GetLocalIP()
	return fmt.Sprintf("stratum+tcp://%s:%d", localIP, a.config.Stratum.Port)
}

// GetMiningMode returns the current mining mode ("solo" or "proxy").
func (a *App) GetMiningMode() string {
	mode := a.config.MiningMode
	if mode == "" {
		return "solo"
	}
	return mode
}

// TestUpstreamConnection tests connectivity to an upstream pool.
func (a *App) TestUpstreamConnection(url, worker, password string) map[string]interface{} {
	if password == "" {
		password = "x"
	}

	uc := upstream.NewClient(url, worker, password, a.log)

	// Wire a callback to detect first job arrival so we don't have
	// to sleep a fixed 2 seconds — return as soon as nBits is available.
	gotJob := make(chan struct{}, 1)
	uc.OnJob = func(_ *upstream.JobParams) {
		select {
		case gotJob <- struct{}{}:
		default:
		}
	}

	err := uc.Connect()
	if err != nil {
		return map[string]interface{}{
			"connected": false,
			"error":     err.Error(),
		}
	}
	defer uc.Stop()

	// Wait for the first job (gives us nBits for difficulty), up to 3s.
	select {
	case <-gotJob:
	case <-time.After(3 * time.Second):
	}

	result := map[string]interface{}{
		"connected":       true,
		"extranonce1":     uc.Extranonce1(),
		"extranonce2Size": uc.Extranonce2Size(),
		"localEN2Size":    uc.LocalEN2Size(),
		"upstreamDiff":    uc.UpstreamDifficulty(),
	}

	if nbits := uc.LastNBits(); nbits != "" {
		result["lastNBits"] = nbits
		// Compute network difficulty from nBits
		target := stratum.CompactToBig(nbits)
		if target.Sign() > 0 {
			pdiff1 := stratum.Pdiff1Target()
			netDiff := new(big.Float).SetInt(pdiff1)
			netDiff.Quo(netDiff, new(big.Float).SetInt(target))
			nd, _ := netDiff.Float64()
			result["networkDiff"] = nd
		}
	}

	return result
}

// GetUpstreamStatus returns connection state of the upstream pool.
func (a *App) GetUpstreamStatus() map[string]interface{} {
	a.svcMu.RLock()
	uc := a.upstream
	sv2c := a.sv2Client
	router := a.proxyRouter
	srv := a.stratum
	a.svcMu.RUnlock()

	if sv2c != nil {
		channelID, _, extranonceSize := sv2c.ChannelInfo()
		return map[string]interface{}{
			"connected":      sv2c.IsConnected(),
			"mode":           "sv2proxy",
			"channelID":      channelID,
			"extranonceSize": extranonceSize,
		}
	}

	if router != nil {
		clientA := router.Client(proxysplit.LabelA)
		clientB := router.Client(proxysplit.LabelB)
		status := router.Status()
		connA := clientA != nil && clientA.IsConnected()
		connB := clientB != nil && clientB.IsConnected()
		var diffA, diffB float64
		if clientA != nil {
			diffA = clientA.UpstreamDifficulty()
		}
		if clientB != nil {
			diffB = clientB.UpstreamDifficulty()
		}
		return map[string]interface{}{
			"connected":     connA || connB,
			"mode":          "proxy",
			"split":         true,
			"activePool":    status.ActivePool,
			"splitPercentA": status.SplitPercentA,
			"poolA": map[string]interface{}{
				"connected":    connA,
				"authorized":   clientA != nil && clientA.IsAuthorized(),
				"upstreamDiff": diffA,
				"healthy":      status.HealthyA,
			},
			"poolB": map[string]interface{}{
				"connected":    connB,
				"authorized":   clientB != nil && clientB.IsAuthorized(),
				"upstreamDiff": diffB,
				"healthy":      status.HealthyB,
			},
		}
	}

	// Per-miner pass-through has no single shared upstream — each miner owns its
	// own connection to the pool. Report "connected" when the stratum server is
	// running with active miners rather than reading the (nil) shared client.
	if a.config.MiningMode == "proxy" && a.config.Proxy.PassThrough {
		running, n := false, 0
		if srv != nil {
			running = srv.IsRunning()
			n = srv.SessionCount()
		}
		return map[string]interface{}{
			"connected":   running && n > 0,
			"passThrough": true,
			"minerCount":  n,
			"mode":        "proxy",
		}
	}

	if uc == nil {
		return map[string]interface{}{
			"connected": false,
			"mode":      a.GetMiningMode(),
		}
	}
	return map[string]interface{}{
		"connected":    uc.IsConnected(),
		"authorized":   uc.IsAuthorized(),
		"extranonce1":  uc.Extranonce1(),
		"upstreamDiff": uc.UpstreamDifficulty(),
		"mode":         "proxy",
	}
}

// GetProxyDiagnostics returns proxy share pipeline counters for debugging.
func (a *App) GetProxyDiagnostics() map[string]interface{} {
	a.svcMu.RLock()
	srv := a.stratum
	a.svcMu.RUnlock()

	if srv == nil || !srv.IsProxyMode() {
		return map[string]interface{}{"enabled": false}
	}
	d := srv.GetProxyDiagnostics()
	result := map[string]interface{}{
		"enabled":        true,
		"sharesIn":       d.SharesIn,
		"sharesFwd":      d.SharesFwd,
		"sharesAccepted": d.SharesAccepted,
		"sharesRejected": d.SharesRejected,
		"sharesBelow":    d.SharesBelow,
		"sharesDupe":     d.SharesDupe,
		"upstreamDiff":   d.UpstreamDiff,
		"minerDiffs":     d.MinerDiffs,
	}

	a.svcMu.RLock()
	router := a.proxyRouter
	a.svcMu.RUnlock()
	if router != nil {
		st := router.Status()
		result["split"] = true
		result["activePool"] = st.ActivePool
		result["splitPercentA"] = st.SplitPercentA
		result["sharesFwdA"] = st.SharesFwdA
		result["sharesFwdB"] = st.SharesFwdB
		result["switchCount"] = st.SwitchCount
		if !st.LastSwitchAt.IsZero() {
			result["lastSwitchAt"] = st.LastSwitchAt.Unix()
		}
		result["poolAHealthy"] = st.HealthyA
		result["poolBHealthy"] = st.HealthyB
	}

	return result
}

// SwitchActivePool manually switches which pool is "active" in dual-pool
// hashrate-split mode (operator override — the configured percentage split
// drives this automatically otherwise). label must be "A" or "B". No-op if
// splitting isn't currently running.
func (a *App) SwitchActivePool(label string) error {
	a.svcMu.RLock()
	router := a.proxyRouter
	a.svcMu.RUnlock()
	if router == nil {
		return fmt.Errorf("hashrate splitting is not active")
	}
	return router.Switch(label)
}

// updateNetworkDiffFromNBits computes network difficulty from a compact target.
func (a *App) updateNetworkDiffFromNBits(nbitsHex string) {
	nd, ok := networkDiffFromNBits(nbitsHex)
	if !ok {
		return
	}
	a.netMu.Lock()
	a.networkDiff = nd
	a.netMu.Unlock()
}

// networkDiffFromNBits converts a compact-target hex string (as sent in a
// stratum job's nBits field) to a network difficulty float. ok is false for
// an empty/malformed input. Shared by the global network-diff tracker above
// and the per-pool (split mode) network-diff readout in GetDashboardStats.
func networkDiffFromNBits(nbitsHex string) (float64, bool) {
	if nbitsHex == "" {
		return 0, false
	}
	nbitsBytes, err := hex.DecodeString(nbitsHex)
	if err != nil || len(nbitsBytes) != 4 {
		return 0, false
	}
	_ = binary.BigEndian.Uint32(nbitsBytes) // validate it parses

	target := stratum.CompactToBig(nbitsHex)
	if target.Sign() <= 0 {
		return 0, false
	}

	pdiff1 := stratum.Pdiff1Target()
	netDiffF := new(big.Float).SetInt(pdiff1)
	netDiffF.Quo(netDiffF, new(big.Float).SetInt(target))
	nd, _ := netDiffF.Float64()
	return nd, true
}

// === Database ===

// GetDatabaseInfo returns the database file path and total disk usage in bytes.
func (a *App) GetDatabaseInfo() map[string]interface{} {
	if a.db == nil {
		return map[string]interface{}{"path": "", "size": 0}
	}
	shareRows, _ := a.db.ShareRowCount()
	return map[string]interface{}{
		"path":      a.db.Path(),
		"size":      a.db.Size(),
		"shareRows": shareRows,
		"maxSizeMB": a.config.App.DBMaxSizeMB,
	}
}

// === Logs ===

func (a *App) GetRecentLogs(count int) []logger.LogEntry {
	if a.log == nil {
		return nil
	}
	return a.log.GetEntries(count)
}

func (a *App) SetLogLevel(level string) {
	if a.log != nil {
		a.log.SetLevel(level)
	}
	a.config.App.LogLevel = level
	a.config.Save()
}

// === Internal ===

func (a *App) statsLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	hashrateTicker := time.NewTicker(60 * time.Second)
	defer hashrateTicker.Stop()

	nodeRefreshTicker := time.NewTicker(30 * time.Second)
	defer nodeRefreshTicker.Stop()

	cumulativeTicker := time.NewTicker(5 * time.Minute)
	defer cumulativeTicker.Stop()

	pruneTicker := time.NewTicker(1 * time.Hour)
	defer pruneTicker.Stop()

	proxyStatsTicker := time.NewTicker(30 * time.Second)
	defer proxyStatsTicker.Stop()

	for {
		select {
		case <-a.stopStats:
			return
		case <-ticker.C:
			stats := a.GetDashboardStats()
			a.emit("stats:updated", stats)
		case <-hashrateTicker.C:
			hashrate := a.stats.EstimateHashrate()
			shareRate := a.stats.EstimateShareRate()
			a.stats.RecordHashrate(hashrate, shareRate)
			if a.db != nil {
				a.db.InsertHashrate(time.Now().Unix(), hashrate, shareRate)
			}
			// Update per-miner hashrates in registry
			for _, m := range a.registry.GetAll() {
				hr := a.stats.EstimateMinerHashrate(m.ID)
				a.registry.UpdateHashrate(m.ID, hr)
			}
		case <-cumulativeTicker.C:
			a.saveCumulativeStats()
		case <-pruneTicker.C:
			a.pruneOldData()
		case <-nodeRefreshTicker.C:
			a.refreshNodeInfo()
		case <-proxyStatsTicker.C:
			a.svcMu.RLock()
			srv := a.stratum
			a.svcMu.RUnlock()
			if srv != nil && srv.IsProxyMode() {
				d := srv.GetProxyDiagnostics()
				fwdRate := float64(0)
				if d.SharesValid > 0 {
					fwdRate = float64(d.SharesFwd) / float64(d.SharesValid) * 100
				}
				rejectRate := float64(0)
				if d.SharesFwd > 0 {
					rejectRate = float64(d.SharesRejected) / float64(d.SharesFwd) * 100
				}
				dropped := d.SharesIn - d.SharesValid - d.SharesDupe - d.SharesStale
				a.log.Infof("proxy", "[STATS] in=%d valid=%d stale=%d dupe=%d other_reject=%d | fwd=%d(%.1f%%) accepted=%d rejected=%d(%.1f%%) below=%d upDiff=%.2f",
					d.SharesIn, d.SharesValid, d.SharesStale, d.SharesDupe, dropped,
					d.SharesFwd, fwdRate, d.SharesAccepted, d.SharesRejected, rejectRate,
					d.SharesBelow, d.UpstreamDiff)
				for name, diff := range d.MinerDiffs {
					dupes := d.MinerDupes[name]
					accepted := d.MinerAccepted[name]
					total := accepted + dupes
					dupeRate := float64(0)
					if total > 0 {
						dupeRate = float64(dupes) / float64(total) * 100
					}
					a.log.Infof("proxy", "[STATS]   miner=%s accepted=%d dupes=%d(%.1f%%) total=%d diff=%.2f",
						name, accepted, dupes, dupeRate, total, diff)
				}
			}
		}
	}
}

func (a *App) refreshNodeInfo() {
	// In proxy mode, network info comes from upstream job nBits
	if a.config.MiningMode == "proxy" {
		return
	}
	if a.nodeClient == nil {
		return
	}
	if info, err := a.nodeClient.GetMiningInfo(); err == nil {
		// For multi-algo coins (DGB), use the per-algorithm difficulty and
		// hashrate from the "difficulties"/"networkhashesps" maps. These are
		// always correct regardless of which algorithm's turn it is.
		miningAlgo := coin.Get(a.config.Mining.Coin).MiningAlgo

		a.netMu.Lock()
		a.blockHeight = info.Blocks
		if miningAlgo != "" && len(info.Difficulties) > 0 {
			if algoDiff, ok := info.Difficulties[miningAlgo]; ok {
				a.networkDiff = algoDiff
			}
			if algoHash, ok := info.NetworkHashesPSs[miningAlgo]; ok {
				a.networkHashrate = algoHash
			}
		} else {
			a.networkDiff = info.Difficulty
			a.networkHashrate = info.NetworkHashPS
		}
		a.netMu.Unlock()
	}
}

func (a *App) loadStatsFromDB() {
	if a.db == nil {
		return
	}

	cumulative, err := a.db.LoadCumulativeStats()
	if err != nil {
		if a.log != nil {
			a.log.Errorf("app", "failed to load cumulative stats: %v", err)
		}
		return
	}

	// Load 7 days of hashrate history
	since := time.Now().Add(-7 * 24 * time.Hour).Unix()
	history, err := a.db.LoadHashrateHistory(since)
	if err != nil {
		if a.log != nil {
			a.log.Errorf("app", "failed to load hashrate history: %v", err)
		}
	}

	var points []miner.HashratePoint
	for _, h := range history {
		points = append(points, miner.HashratePoint{
			Timestamp:       h.Timestamp,
			Hashrate:        h.Hashrate,
			SharesPerSecond: h.SharesPerSecond,
		})
	}

	a.stats.LoadFromDB(
		cumulative.TotalAccepted,
		cumulative.TotalRejected,
		cumulative.BlocksFound,
		cumulative.BestDifficulty,
		points,
	)

	if a.log != nil {
		a.log.Infof("app", "restored stats: %d accepted, %d rejected, %d blocks, %d hashrate points",
			cumulative.TotalAccepted, cumulative.TotalRejected, cumulative.BlocksFound, len(points))
	}
}

// recentShareBarCount caps the in-memory ring buffer backing the dashboard's
// "Top Share Difficulty" bar graph (last N accepted shares).
const recentShareBarCount = 48

// ShareBarPoint is one bar in the dashboard's recent-share-difficulty graph.
type ShareBarPoint struct {
	Time       int64   `json:"time"` // unix ms
	Difficulty float64 `json:"difficulty"`
}

// LastShareInfo is the most recently accepted share's full decode-ready
// detail (nonce/header/hash), for the dashboard's "Last Accepted Share" panel.
// Mirrors asicpool's wallet-page equivalent. In-memory/live only — not
// persisted, so it resets on restart (same as asicpool's per-session view).
type LastShareInfo struct {
	Header     string  `json:"header"`
	Nonce      string  `json:"nonce"`
	Hash       string  `json:"hash"`
	Difficulty float64 `json:"difficulty"`
	Time       int64   `json:"time"` // unix ms
	Worker     string  `json:"worker"`
}

// loadShareBarsFromDB seeds the recent-share bar graph from persisted shares
// so it isn't empty right after a restart.
func (a *App) loadShareBarsFromDB() {
	if a.db == nil {
		return
	}
	entries, err := a.db.RecentAcceptedShares(recentShareBarCount)
	if err != nil {
		if a.log != nil {
			a.log.Errorf("app", "failed to load recent share bars: %v", err)
		}
		return
	}
	bars := make([]ShareBarPoint, len(entries))
	for i, e := range entries {
		bars[i] = ShareBarPoint{Time: e.Timestamp * 1000, Difficulty: e.Difficulty}
	}
	a.shareMu.Lock()
	a.shareBars = bars
	a.shareMu.Unlock()
}

// GetShareBars returns the last N accepted shares' difficulty, oldest-first,
// for the dashboard's bar graph.
func (a *App) GetShareBars() []ShareBarPoint {
	a.shareMu.Lock()
	defer a.shareMu.Unlock()
	out := make([]ShareBarPoint, len(a.shareBars))
	copy(out, a.shareBars)
	return out
}

// GetLastShare returns the most recently accepted share's detail, or nil if
// none has landed yet this session.
func (a *App) GetLastShare() *LastShareInfo {
	a.shareMu.Lock()
	defer a.shareMu.Unlock()
	return a.lastShare
}

func (a *App) saveCumulativeStats() {
	if a.db == nil {
		return
	}

	accepted, rejected, blocks, bestDiff := a.stats.GetCumulativeStats()
	err := a.db.SaveCumulativeStats(database.CumulativeStats{
		TotalAccepted:  accepted,
		TotalRejected:  rejected,
		BestDifficulty: bestDiff,
		BlocksFound:    blocks,
	})
	if err != nil && a.log != nil {
		a.log.Errorf("app", "failed to save cumulative stats: %v", err)
	}
}

func (a *App) pruneOldData() {
	if a.db == nil {
		return
	}

	maxAge := 30 * 24 * time.Hour // 30 days
	if n, err := a.db.PruneShares(maxAge); err != nil {
		if a.log != nil {
			a.log.Errorf("app", "failed to prune shares: %v", err)
		}
	} else if n > 0 && a.log != nil {
		a.log.Infof("app", "pruned %d old shares", n)
	}

	if n, err := a.db.PruneHashrate(maxAge); err != nil {
		if a.log != nil {
			a.log.Errorf("app", "failed to prune hashrate: %v", err)
		}
	} else if n > 0 && a.log != nil {
		a.log.Infof("app", "pruned %d old hashrate entries", n)
	}

	a.enforceSizeCap()
}

// enforceSizeCap trims the oldest shares (and vacuums to reclaim disk) until the
// database is back under App.DBMaxSizeMB. VACUUM is what actually shrinks the
// file, so we re-measure after each pass. Capped iterations avoid a runaway loop
// if the floor (blocks/sessions) alone exceeds the cap.
func (a *App) enforceSizeCap() {
	if a.db == nil || a.config.App.DBMaxSizeMB <= 0 {
		return
	}
	capBytes := int64(a.config.App.DBMaxSizeMB) * 1024 * 1024
	if a.db.Size() <= capBytes {
		return
	}
	var totalTrimmed int64
	for i := 0; i < 6; i++ {
		if a.db.Size() <= capBytes {
			break
		}
		n, err := a.db.TrimOldestShares(0.20)
		if err != nil {
			if a.log != nil {
				a.log.Errorf("app", "size cap: trim shares: %v", err)
			}
			return
		}
		if n == 0 {
			break // nothing left to trim in shares
		}
		totalTrimmed += n
		if err := a.db.Vacuum(); err != nil {
			if a.log != nil {
				a.log.Errorf("app", "size cap: vacuum: %v", err)
			}
			return
		}
	}
	if totalTrimmed > 0 && a.log != nil {
		a.log.Infof("app", "size cap (%d MB): trimmed %d shares, db now %s",
			a.config.App.DBMaxSizeMB, totalTrimmed, formatBytesGo(a.db.Size()))
	}
}

// formatBytesGo renders a byte count as a short human string for logs.
func formatBytesGo(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// CompactDatabase runs VACUUM to reclaim freed space. Returns before/after sizes.
func (a *App) CompactDatabase() (map[string]interface{}, error) {
	if a.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	before := a.db.Size()
	if err := a.db.Vacuum(); err != nil {
		return nil, err
	}
	after := a.db.Size()
	if a.log != nil {
		a.log.Infof("app", "compacted db: %s → %s", formatBytesGo(before), formatBytesGo(after))
	}
	return map[string]interface{}{"before": before, "after": after, "reclaimed": before - after}, nil
}

// ClearStatistics wipes shares/hashrate/session history and reclaims disk.
// Found blocks and lifetime cumulative totals are preserved.
func (a *App) ClearStatistics() (int64, error) {
	if a.db == nil {
		return 0, fmt.Errorf("database not available")
	}
	n, err := a.db.ClearStats()
	if err != nil {
		if a.log != nil {
			a.log.Errorf("app", "clear statistics: %v", err)
		}
		return n, err
	}
	if a.log != nil {
		a.log.Infof("app", "cleared statistics: %d shares removed, db now %s", n, formatBytesGo(a.db.Size()))
	}
	return n, nil
}

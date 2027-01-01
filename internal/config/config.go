package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"govault/internal/coin"
)

type Config struct {
	Node    NodeConfig    `json:"node"`
	Stratum StratumConfig `json:"stratum"`
	Mining  MiningConfig  `json:"mining"`
	Vardiff VardiffConfig `json:"vardiff"`
	App     AppConfig     `json:"app"`
	Proxy   ProxyConfig   `json:"proxy"`
	// SV2Proxy configures "sv2proxy" mode — see SV2ProxyConfig's doc comment.
	SV2Proxy SV2ProxyConfig `json:"sv2Proxy,omitempty"`

	// MiningMode selects "solo" (local node), "proxy" (upstream V1 pool), or
	// "sv2proxy" (upstream SV2 Mining Protocol pool, e.g. asicpool's "SV2
	// Sovereign" — see SV2ProxyConfig).
	MiningMode string `json:"miningMode"`

	path string
	mu   sync.RWMutex
}

type ProxyConfig struct {
	URL        string `json:"url"`
	WorkerName string `json:"workerName"`
	Password   string `json:"password"`
	// PassThrough, when true, gives each connected miner its OWN upstream
	// connection authorized with the miner's own worker name (so the pool sees
	// every worker separately and vardiffs each device individually). When false
	// (default) the relay runs shared mode: one upstream connection under
	// WorkerName, all miners aggregated as a single worker on the pool.
	PassThrough bool `json:"passThrough,omitempty"`

	// Split, when non-nil and Enabled, splits shared-mode hashrate between this
	// pool ("Pool A", using the URL/WorkerName/Password fields above) and a
	// second pool ("Pool B") by percentage. Mutually exclusive with PassThrough.
	// nil (the default/zero value) means existing single-pool configs are
	// completely unaffected.
	Split *SplitConfig `json:"split,omitempty"`
}

// SV2ProxyConfig configures "sv2proxy" mode: GoVault acts as a Stratum V2
// Job Declaration Client (JDC) companion — a local ASIC still speaks plain
// V1 to GoVault (same as "proxy" mode), but GoVault's OWN upstream
// connection to the pool speaks SV2 Mining Protocol instead of V1. See
// internal/sv2/docs/SV2_JDC_NOTES.md for the full picture; this mode wires
// internal/sv2proxy.Wire, Mining Protocol only — the Job Declaration half
// (JD field below) needs a local node to build its own templates/tx sets
// from and currently has no lifecycle wiring in the live app (periodic
// re-declaration on new blocks, etc.) — flagged as a known gap, not
// silently half-implemented: JD.Enabled is accepted in config but
// startSV2Proxy does not act on it yet.
type SV2ProxyConfig struct {
	Address string `json:"address"` // host:port of the pool's SV2 Mining Protocol listener
	// AuthorityPubkey is the pool's published base58check pubkey string
	// (e.g. from its admin panel / public config page) — pinned against on
	// every connection; a mismatch is treated as a possible MITM and refused,
	// never silently accepted. See sv2.DecodeAuthorityPubkeyBase58.
	AuthorityPubkey string `json:"authorityPubkey"`
	// PayoutAddress is this miner's own address — SOLO pools pay it
	// directly on-chain (the whole point of SV2 Extended Channel SOLO, same
	// non-custodial model V1 solo-direct-to-coinbase already uses). Becomes
	// the wallet part of OpenExtendedMiningChannel's user_identity.
	PayoutAddress string `json:"payoutAddress"`
	WorkerName    string `json:"workerName,omitempty"`

	// PrefixBytes is how many bytes of the upstream channel's extranonce2
	// space sv2proxy.Wire reserves as each local miner's own identity, so
	// more than one local ASIC can share this one upstream SV2 channel —
	// see sv2proxy.Wire's own doc comment. Defaults to 1 (multi-miner
	// sharing stays on) when nil/unset. Some real ASIC firmware hardcodes
	// an assumption that extranonce1 is exactly 4 bytes (the near-universal
	// convention) and silently mis-hashes every share when given GoVault's
	// default 5-byte extranonce1 (4-byte upstream prefix + 1 multiplexing
	// byte) — found against a real device that mined correctly in solo
	// mode (clean 4-byte en1) but computed garbage in sv2proxy mode until
	// this was set to 0. Set explicitly to 0 to drop multi-miner sharing
	// and give the single local ASIC a clean 4-byte en1 instead.
	PrefixBytes *int `json:"prefixBytes,omitempty"`

	JD *SV2JDConfig `json:"jd,omitempty"`
}

// SV2JDConfig configures the optional Job Declaration ("SV2 Sovereign")
// half of sv2proxy mode. See SV2ProxyConfig's doc comment — accepted here
// but not yet acted on by startSV2Proxy.
type SV2JDConfig struct {
	Enabled bool   `json:"enabled"`
	Address string `json:"address"` // host:port of the pool's JD listener

	// PoolTipSats is how much of each declared block's value this JDC
	// offers the pool's own output — per spec, a JDC may under-allocate
	// this (the pool's only recourse is pricing that job less, not outright
	// rejection), which is what makes this mode "sovereign" rather than
	// just non-custodial-with-extra-steps. Must be at least 1 (the pool
	// rejects a literal zero); defaults to 1 if left at the zero value.
	PoolTipSats int64 `json:"poolTipSats,omitempty"`
}

// SplitConfig configures dual-pool hashrate splitting (shared proxy mode only).
type SplitConfig struct {
	Enabled bool         `json:"enabled"`
	PoolB   PoolEndpoint `json:"poolB"`
	// SplitPercentA is Pool A's share of hashrate, 1-99. Pool B gets the rest.
	SplitPercentA int `json:"splitPercentA"`
}

// PoolEndpoint is a stratum pool connection target.
type PoolEndpoint struct {
	URL        string `json:"url"`
	WorkerName string `json:"workerName"`
	Password   string `json:"password"`
}

type NodeConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	UseSSL   bool   `json:"useSSL"`

	// ZMQBlock is the node's ZMQ hashblock PUB endpoint (e.g.
	// "tcp://127.0.0.1:28332"). When set, it becomes the primary new-block
	// notification path and the RPC poll drops to a slow fallback heartbeat.
	// Empty = poll-only (the node needs no ZMQ configured). Requires the node
	// to run with -zmqpubhashblock=<endpoint>.
	ZMQBlock string `json:"zmqBlock,omitempty"`

	// FallbackPollSec is how often (seconds) to poll getbestblockhash as a
	// fallback while ZMQ is the primary notify path, in case ZMQ drops or the
	// node misses a publish. Only used when ZMQBlock is set. Default 30.
	// Lower it for fast-block or remote-ZMQ coins so an outage can't strand
	// miners on a stale tip for long. Ignored in poll-only mode (fixed 500ms).
	FallbackPollSec int `json:"fallbackPollSec,omitempty"`
}

type StratumConfig struct {
	Port           int  `json:"port"`
	MaxConn        int  `json:"maxConn"`
	MaxConnPerIP   int  `json:"maxConnPerIP"`
	AuthTimeoutSec int  `json:"authTimeoutSec"`
	AutoStart      bool `json:"autoStart"`

	// Security / anti-spam
	BanDurationMinutes    int     `json:"banDurationMinutes"`    // 0 = banning disabled
	InvalidShareThreshold float64 `json:"invalidShareThreshold"` // rejection fraction 0–1, 0 = disabled
	InvalidShareWindow    int     `json:"invalidShareWindow"`    // sliding window size (shares)
	MaxMsgPerSec          float64 `json:"maxMsgPerSec"`          // per-connection msg rate, 0 = disabled
	MaxMsgBurst           int     `json:"maxMsgBurst"`           // burst capacity for rate limiter
	MaxLineSizeKB         int     `json:"maxLineSizeKB"`         // max JSON line length, 0 = disabled
	NTimeMaxDriftSec      int     `json:"nTimeMaxDriftSec"`      // max ntime drift vs now, 0 = disabled
}

type MiningConfig struct {
	Coin          string `json:"coin"`
	PayoutAddress string `json:"payoutAddress"`
	CoinbaseTag   string `json:"coinbaseTag"`
}

type VardiffConfig struct {
	MinDiff         float64 `json:"minDiff"`
	StartDiff       float64 `json:"startDiff"`
	MaxDiff         float64 `json:"maxDiff"`
	TargetTimeSec   int     `json:"targetTimeSec"`
	RetargetTimeSec int     `json:"retargetTimeSec"`
	VariancePct     float64 `json:"variancePct"`
}

type AppConfig struct {
	Theme           string  `json:"theme"`
	LogLevel        string  `json:"logLevel"`
	ElectricityCost float64 `json:"electricityCost"`
	// DBMaxSizeMB caps the SQLite database size. When exceeded, the oldest shares
	// are pruned and the file is vacuumed back under the cap. 0 = unlimited (age-
	// based pruning only).
	DBMaxSizeMB int `json:"dbMaxSizeMB"`
}

func configDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", fmt.Errorf("resolve symlinks: %w", err)
	}
	return filepath.Join(filepath.Dir(exe), "data"), nil
}

// configFilePath returns the config.json path. GOVAULT_CONFIG_FILE overrides it
// (default: <exe>/data/config.json) — appliance builds point it at a persistent,
// writable partition so dashboard edits survive reboots. Default behaviour is
// unchanged when the env var is unset.
func configFilePath() (string, error) {
	if p := os.Getenv("GOVAULT_CONFIG_FILE"); p != "" {
		return p, nil
	}
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

func Load() (*Config, error) {
	path, err := configFilePath()
	if err != nil {
		return nil, fmt.Errorf("config path: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}

	cfg := Defaults()
	cfg.path = path

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if saveErr := cfg.Save(); saveErr != nil {
				return nil, fmt.Errorf("save default config: %w", saveErr)
			}
			return cfg, nil
		}
		return nil, fmt.Errorf("read config: %w", err)
	}

	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	// Backward compat: empty mining mode defaults to solo
	if cfg.MiningMode == "" {
		cfg.MiningMode = "solo"
	}

	return cfg, nil
}

func (c *Config) Save() error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	tmpPath := c.path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return fmt.Errorf("write config tmp: %w", err)
	}

	if err := os.Rename(tmpPath, c.path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename config: %w", err)
	}

	return nil
}

func (c *Config) Update(newCfg *Config) error {
	c.mu.Lock()
	c.Node = newCfg.Node
	c.Stratum = newCfg.Stratum
	c.Mining = newCfg.Mining
	c.Vardiff = newCfg.Vardiff
	c.App = newCfg.App
	c.Proxy = newCfg.Proxy
	c.SV2Proxy = newCfg.SV2Proxy
	c.MiningMode = newCfg.MiningMode
	c.mu.Unlock()
	return c.Save()
}

func (c *Config) Validate() error {
	// Normalize empty mining mode to "solo" for backward compatibility
	if c.MiningMode == "" {
		c.MiningMode = "solo"
	}

	if c.Stratum.Port < 1 || c.Stratum.Port > 65535 {
		return fmt.Errorf("invalid stratum port: %d", c.Stratum.Port)
	}

	if c.MiningMode == "proxy" {
		if c.Proxy.URL == "" {
			return fmt.Errorf("proxy mode requires a pool URL")
		}
		// In pass-through mode each miner authorizes with its own worker name, so
		// a top-level worker isn't required. Shared mode needs one.
		if c.Proxy.WorkerName == "" && !c.Proxy.PassThrough {
			return fmt.Errorf("proxy mode requires a worker name")
		}
		if c.Proxy.Split != nil && c.Proxy.Split.Enabled {
			if c.Proxy.PassThrough {
				return fmt.Errorf("hashrate splitting cannot be combined with pass-through mode")
			}
			if c.Proxy.Split.PoolB.URL == "" {
				return fmt.Errorf("hashrate splitting requires a Pool B URL")
			}
			if c.Proxy.Split.PoolB.WorkerName == "" {
				return fmt.Errorf("hashrate splitting requires a Pool B worker name")
			}
			if c.Proxy.Split.SplitPercentA < 1 || c.Proxy.Split.SplitPercentA > 99 {
				return fmt.Errorf("split percentage must be between 1 and 99")
			}
		}
	} else if c.MiningMode == "sv2proxy" {
		// No local node requirement — same reasoning as "proxy" mode: this
		// is a pure relay, GoVault's own node (if any) is irrelevant to it.
		if c.SV2Proxy.Address == "" {
			return fmt.Errorf("sv2proxy mode requires the pool's SV2 address (host:port)")
		}
		if c.SV2Proxy.AuthorityPubkey == "" {
			return fmt.Errorf("sv2proxy mode requires the pool's authority pubkey")
		}
		if c.SV2Proxy.PayoutAddress == "" {
			return fmt.Errorf("sv2proxy mode requires a payout address")
		}
	} else {
		if c.Node.Port < 1 || c.Node.Port > 65535 {
			return fmt.Errorf("invalid node port: %d", c.Node.Port)
		}
		if c.Mining.PayoutAddress != "" {
			coinDef := coin.Get(c.Mining.Coin)
			if valid, _ := coin.ValidateAddress(coinDef, c.Mining.PayoutAddress); !valid {
				return fmt.Errorf("invalid %s address format: %s", coinDef.Name, c.Mining.PayoutAddress)
			}
		}
	}

	if c.Vardiff.MinDiff <= 0 {
		return fmt.Errorf("vardiff min_diff must be positive")
	}
	if c.Vardiff.TargetTimeSec < 1 {
		return fmt.Errorf("vardiff target_time must be at least 1 second")
	}
	return nil
}

func (c *Config) GetPath() string {
	return c.path
}

// dataDir is where the DB and logs live. GOVAULT_DATA_DIR overrides it (default:
// the config.json directory) — appliance builds point it at tmpfs so the SQLite
// DB and logs stay off the (vfat, wear-sensitive) config partition. Default
// behaviour is unchanged when the env var is unset.
func (c *Config) dataDir() string {
	if d := os.Getenv("GOVAULT_DATA_DIR"); d != "" {
		return d
	}
	return filepath.Dir(c.path)
}

func (c *Config) LogDir() string {
	return filepath.Join(c.dataDir(), "logs")
}

func (c *Config) DBPath() string {
	return filepath.Join(c.dataDir(), "govault.db")
}

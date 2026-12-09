package sv2proxy

import (
	"testing"

	"govault/internal/coin"
	"govault/internal/config"
	"govault/internal/logger"
	"govault/internal/stratum"
	"govault/internal/sv2"
)

// TestWireRejectsTooSmallExtranonceSpace needs no live network connection:
// a zero-value *sv2.Client's ChannelInfo() reports extranonceSize=0, which
// can never fit any positive prefixBytes — exercises Wire's own arithmetic
// guard directly. The "happy path" (OnJob/OnShareForward actually firing
// against a real upstream) is verified manually against a real asicpool
// server instead of an automated test here — see docs/SV2_JDC_NOTES.md:
// building a correct from-scratch Noise responder test double a fourth
// time (this repo's own package has none to reuse — internal/sv2 is
// deliberately client-only, see client.go's doc comment) risks introducing
// a transcription bug in hand-copied crypto code for marginal benefit,
// when a real pool to test against already exists and the manual
// cross-check recipe is already proven (see the notes doc).
func TestWireRejectsTooSmallExtranonceSpace(t *testing.T) {
	server := newTestStratumServer(t)
	client := &sv2.Client{} // zero-value, unconnected
	if err := Wire(server, client, 1); err == nil {
		t.Fatal("expected an error for a channel whose extranonce2 size can't fit the requested prefix")
	}
}

func newTestStratumServer(t *testing.T) *stratum.Server {
	t.Helper()
	cfg := &config.StratumConfig{MaxConn: 10, MaxConnPerIP: 10}
	miningCfg := &config.MiningConfig{Coin: "XCC", PayoutAddress: "1BoatSLRHtKNngkdXEeobR76b53LETtpyT", CoinbaseTag: "/crosscheck/"}
	vcfg := &config.VardiffConfig{MinDiff: 1, StartDiff: 16, MaxDiff: 2e9, TargetTimeSec: 15, RetargetTimeSec: 30, VariancePct: 30}
	coinDef := &coin.CoinDef{Name: "CrossCheck", Symbol: "XCC", P2PKHVersion: 0x00}
	log, err := logger.New(t.TempDir(), "error")
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	t.Cleanup(func() { log.Close() })
	return stratum.NewServer(cfg, miningCfg, vcfg, nil, log, coinDef)
}

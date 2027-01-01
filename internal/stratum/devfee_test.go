package stratum

import (
	"encoding/binary"
	"encoding/hex"
	"testing"

	"govault/internal/coin"
	"govault/internal/devfee"
	"govault/internal/node"
)

// TestBuildCoinbaseDevFeeSplit verifies solo-mode's coinbase actually carves
// out GoVault's 1% dev/pool-support fee (internal/devfee) as a real output
// paying the configured fee address, with the user's own output reduced by
// exactly that amount — for a coin devfee.Address has an entry for.
func TestBuildCoinbaseDevFeeSplit(t *testing.T) {
	coinDef := coin.Get("bch")
	userAddr := "bitcoincash:qpm2qsznhks23z7629mms6s4cwef74vcwvy22gdx6a" // well-known test vector, valid CashAddr
	jm := NewJobManager(userAddr, "/test/", 4, coinDef)

	feeAddr, ok := devfee.Address["bch"]
	if !ok {
		t.Fatal("expected devfee.Address to have a bch entry for this test to be meaningful")
	}
	if jm.devFeeAddress != feeAddr {
		t.Fatalf("JobManager.devFeeAddress = %q, want %q", jm.devFeeAddress, feeAddr)
	}

	const coinbaseValue = int64(625_000_000) // 6.25 BCH in satoshis
	tmpl := &node.BlockTemplate{
		Height:        12345,
		CoinbaseValue: coinbaseValue,
	}

	cb1Hex, cb2Hex, err := jm.buildCoinbase(tmpl, 4)
	if err != nil {
		t.Fatalf("buildCoinbase: %v", err)
	}
	cb1, err := hex.DecodeString(cb1Hex)
	if err != nil {
		t.Fatalf("decode coinbase1: %v", err)
	}
	cb2, err := hex.DecodeString(cb2Hex)
	if err != nil {
		t.Fatalf("decode coinbase2: %v", err)
	}

	// Full tx = coinbase1 + extranonce1(4) + extranonce2(4) + coinbase2.
	full := append(append(append([]byte{}, cb1...), make([]byte, 8)...), cb2...)

	// Walk past: version(4) + input count(1) + prevout(36) + scriptSig varint
	// + scriptSig bytes + sequence(4) to reach the output section.
	off := 4 + 1 + 36
	scriptSigLen := int(full[off])
	off += 1 + scriptSigLen + 4

	outputCount := full[off]
	off++
	if outputCount != 2 {
		t.Fatalf("output count = %d, want 2 (payout + devfee, no segwit/XEC outputs for BCH)", outputCount)
	}

	readOutput := func() int64 {
		val := int64(binary.LittleEndian.Uint64(full[off : off+8]))
		off += 8
		scriptLen := int(full[off])
		off += 1 + scriptLen
		return val
	}

	payoutVal := readOutput()
	feeVal := readOutput()

	wantFee := coinbaseValue / 100
	if feeVal != wantFee {
		t.Errorf("devfee output value = %d, want %d (1%% of %d)", feeVal, wantFee, coinbaseValue)
	}
	if payoutVal != coinbaseValue-wantFee {
		t.Errorf("payout output value = %d, want %d", payoutVal, coinbaseValue-wantFee)
	}
	if payoutVal+feeVal != coinbaseValue {
		t.Errorf("payout+fee = %d, want exactly coinbaseValue %d (no value created/destroyed)", payoutVal+feeVal, coinbaseValue)
	}
}

// TestBuildCoinbaseNoDevFeeForUnconfiguredCoin verifies a coin with no
// devfee.Address entry mines fee-free — never guesses or defaults to
// another coin's address format.
func TestBuildCoinbaseNoDevFeeForUnconfiguredCoin(t *testing.T) {
	coinDef := coin.Get("xec")
	if devfee.Enabled(coinDef.CoinID) {
		t.Skip("xec has a devfee address configured; this test no longer exercises the no-fee path")
	}
	jm := NewJobManager("ecash:qpm2qsznhks23z7629mms6s4cwef74vcwvhanehxu", "/test/", 4, coinDef)
	if jm.devFeeAddress != "" {
		t.Fatalf("devFeeAddress = %q, want empty for a coin with no devfee.Address entry", jm.devFeeAddress)
	}
}

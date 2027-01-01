// Package devfee centralizes GoVault's 1% dev/pool-support fee, disclosed
// here rather than hidden in scattered callsites:
//
//   - Solo mode (GoVault's own local-node coinbase, see
//     stratum.JobManager.buildCoinbase): a flat 1% of any block found is
//     split into a second coinbase output paying Address[coin] instead of
//     the user's payout address.
//   - Proxy / sv2proxy relay modes: ~1% of mining time is time-sliced to a
//     second upstream identity under Address[coin] instead of the user's
//     own, via the same weighted-switch mechanism as dual-pool splitting
//     (internal/proxysplit.Router for "proxy"; the sv2 equivalent is a
//     separate, not-yet-built follow-up — see SV2ProxyConfig's doc comment).
//
// Address is keyed by coin ID so a coin with no entry here gets NO fee
// charged at all — never guessed or defaulted to a different coin's address
// format. Add an entry to enable the fee for that coin.
package devfee

// PercentWhole is the fee size as a whole percent (not a fraction) — used
// both for the solo coinbase integer-satoshi split and the proxy-mode
// weighted pool-switch percentage.
const PercentWhole = 1

// Address maps a coin's config ID (coin.CoinDef.CoinID, e.g. "bch") to the
// fee-receiving address for that coin.
var Address = map[string]string{
	"bch":  "12h4wEWASJFMFvepTRCCdXNwmF8myn7GE4",
	"btc":  "bc1qvkw2epneh7y6pp9dpn7uc5h0mqm0n95669uzd7",
	"dgb":  "DFXnJg2MbAqW4jYBTmic1W3pP6nN1HWq3d",
	"btcs": "bs1qxpx2u7rrhfredzt99z4tjf7ycgqmhgnnu503ym",
}

// Enabled reports whether a fee address is configured for the given coin ID.
func Enabled(coinID string) bool {
	_, ok := Address[coinID]
	return ok
}

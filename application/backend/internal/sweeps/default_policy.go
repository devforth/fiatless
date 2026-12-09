package sweeps

import "github.com/devforth/fiatless/application/backend/internal/models"

type defaultAmounts struct{ minimum, retain string }

// By native or not, then chain id and coin: a native of another EVM chain, a console-added one too, has none.
var eip155Defaults = map[bool]map[[2]string]defaultAmounts{
	true: {
		// 21,000 gas at 200 gwei is 0.0042 ETH.
		{"1", "eth"}: {"0.01", "0"}, {"11155111", "eth"}: {"0.01", "0"},
		// 21,000 gas at 100 gwei is 0.0021 BNB.
		{"56", "bnb"}: {"0.05", "0"}, {"97", "bnb"}: {"0.05", "0"},
	},
	// A top-up and a token transfer, 86,000 gas: at 100 gwei 0.0086 ETH (about 30 USD); at 20 gwei 0.0017 BNB.
	false: {
		{"1", "usdt"}: {"50", "0"}, {"1", "usdc"}: {"50", "0"},
		{"11155111", "usdt"}: {"50", "0"}, {"11155111", "usdc"}: {"50", "0"},
		{"56", "usdt"}: {"20", "0"}, {"56", "usdc"}: {"20", "0"},
		{"97", "usdt"}: {"20", "0"}, {"97", "usdc"}: {"20", "0"},
	},
}

// Each minimum is sized against the worst fee its sweep pays; testnets take their mainnet's numbers.
var defaultPolicies = map[string]func(reference string, native bool, coin string) (defaultAmounts, bool){
	EIP155Profile.Namespace: func(reference string, native bool, coin string) (defaultAmounts, bool) {
		amounts, ok := eip155Defaults[native][[2]string{reference, coin}]
		return amounts, ok
	},
	TronProfile.Namespace: func(_ string, native bool, coin string) (defaultAmounts, bool) {
		switch {
		// Bandwidth burnt for a transfer, 270 bytes at 1,000 sun: 0.27 TRX.
		case native && coin == "trx":
			return defaultAmounts{"50", "0"}, true
		// A token transfer to a new holder, 130,000 energy at 210 sun, plus its top-up: about 28 TRX (7 USD).
		case !native && (coin == "usdt" || coin == "usdc"):
			return defaultAmounts{"20", "0"}, true
		}
		return defaultAmounts{}, false
	},
	SolanaProfile.Namespace: func(_ string, native bool, coin string) (defaultAmounts, bool) {
		switch {
		// One signature, 5,000 lamports; a retain of 0 leaves no account half-funded.
		case native && coin == "sol":
			return defaultAmounts{"0.05", "0"}, true
		// The fee payer's signature and, once, the treasury's token account rent: 0.0021 SOL.
		case !native && coin == "usdc":
			return defaultAmounts{"10", "0"}, true
		}
		return defaultAmounts{}, false
	},
	// A payment's fee is 10 drops; the planner keeps the account reserve on top of the retain.
	XRPLProfile.Namespace: func(_ string, native bool, coin string) (defaultAmounts, bool) {
		if native && coin == "xrp" {
			return defaultAmounts{"20", "0"}, true
		}
		return defaultAmounts{}, false
	},
}

// The policy a network writes for an asset no person set one for; false: it waits for a person's minimum.
func DefaultSweepPolicy(
	namespace, reference string, standard models.AssetStandard, coin string,
) (string, string, bool) {
	defaults, ok := defaultPolicies[namespace]
	if !ok {
		return "", "", false
	}
	amounts, ok := defaults(reference, standard == models.AssetStandardNative, coin)
	return amounts.minimum, amounts.retain, ok
}

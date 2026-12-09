package sweeps

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// Every named asset sweeps by itself at the controller's minimum, which the lane accepts; anything else waits.
func TestEveryDefaultSweepPolicyIsTheNamedOneAndTheLaneAcceptsIt(t *testing.T) {
	t.Parallel()
	native, erc20, trc20, spl := models.AssetStandardNative, models.AssetStandardEVMERC20,
		models.AssetStandardTronTRC20, models.AssetStandardSolanaSPL
	for _, c := range []struct {
		namespace, reference string
		standard             models.AssetStandard
		coin                 string
		decimals             int
		minimum, retain      string
	}{
		{"eip155", "1", native, "eth", 18, "0.01", "0"},
		{"eip155", "11155111", native, "eth", 18, "0.01", "0"},
		{"eip155", "56", native, "bnb", 18, "0.05", "0"},
		{"eip155", "97", native, "bnb", 18, "0.05", "0"},
		{"eip155", "1", erc20, "usdt", 6, "50", "0"},
		{"eip155", "1", erc20, "usdc", 6, "50", "0"},
		{"eip155", "11155111", erc20, "usdt", 6, "50", "0"},
		{"eip155", "11155111", erc20, "usdc", 6, "50", "0"},
		{"eip155", "56", erc20, "usdt", 18, "20", "0"},
		{"eip155", "56", erc20, "usdc", 18, "20", "0"},
		{"eip155", "97", erc20, "usdt", 18, "20", "0"},
		{"eip155", "97", erc20, "usdc", 18, "20", "0"},
		{"tron", "0x2b6653dc", native, "trx", 6, "50", "0"},
		{"tron", "0xcd8690dc", native, "trx", 6, "50", "0"},
		{"tron", "0x2b6653dc", trc20, "usdt", 6, "20", "0"},
		{"tron", "0xcd8690dc", trc20, "usdc", 6, "20", "0"},
		{"solana", "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp", native, "sol", 9, "0.05", "0"},
		{"solana", "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", spl, "usdc", 6, "10", "0"},
		{"xrpl", "0", native, "xrp", 6, "20", "0"},
		{"xrpl", "1", native, "xrp", 6, "20", "0"},
	} {
		minimum, retain, ok := DefaultSweepPolicy(c.namespace, c.reference, c.standard, c.coin)
		if !ok || minimum != c.minimum || retain != c.retain {
			t.Errorf("%s %s %s %s: default %q/%q (%t), want %q/%q",
				c.namespace, c.reference, c.standard, c.coin, minimum, retain, ok, c.minimum, c.retain)
			continue
		}
		decimals := c.decimals
		if _, _, err := ValidateEnteredPolicy(c.namespace, c.standard, &decimals, minimum, retain); err != nil {
			t.Errorf("%s %s %s %s: the lane refuses its own default: %v", c.namespace, c.reference, c.standard, c.coin, err)
		}
	}

	// Another EVM chain's native, an unnamed token, a token named like a native, Bitcoin: a person sets these.
	for _, c := range []struct {
		namespace, reference string
		standard             models.AssetStandard
		coin                 string
	}{
		{"eip155", "8453", native, "eth"},
		{"eip155", "137", native, "pol"},
		{"eip155", "8453", erc20, "usdc"},
		{"eip155", "1", erc20, "dai"},
		{"eip155", "1", erc20, "eth"},
		{"eip155", "1", native, "usdt"},
		{"tron", "0x2b6653dc", trc20, "btt"},
		{"tron", "0x2b6653dc", native, "usdt"},
		{"solana", "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp", spl, "usdt"},
		{"solana", "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp", native, "usdc"},
		{"xrpl", "0", models.AssetStandardXRPLIssued, "usd"},
		{"bip122", "000000000019d6689c085ae165831e93", native, "btc"},
		{"", "1", native, "eth"},
	} {
		if minimum, retain, ok := DefaultSweepPolicy(c.namespace, c.reference, c.standard, c.coin); ok {
			t.Errorf("%s %s %s %s: default %q/%q, want none", c.namespace, c.reference, c.standard, c.coin, minimum, retain)
		}
	}
}

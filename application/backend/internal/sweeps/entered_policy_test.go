package sweeps

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

func TestValidateEnteredPolicyRefusesWhatTheLaneWouldSkipInSilence(t *testing.T) {
	t.Parallel()
	six, nine, eighteen := 6, 9, 18

	for _, test := range []struct {
		name      string
		namespace string
		standard  models.AssetStandard
		decimals  *int
		minimum   string
		retain    string
		// wantErr is a fragment of the refusal; empty means accepted.
		wantErr string
		// wantMinimum and wantRetain are the canonical amounts on acceptance.
		wantMinimum, wantRetain string
	}{
		{
			name:      "a threshold typed with a trailing zero is the same threshold",
			namespace: "tron", standard: models.AssetStandardTronTRC20, decimals: &six,
			minimum: "1.0", retain: "0.50", wantMinimum: "1", wantRetain: "0.5",
		},
		{
			name:      "a threshold at the token's own precision",
			namespace: "tron", standard: models.AssetStandardTronTRC20, decimals: &six,
			minimum: "0.000001", retain: "0", wantMinimum: "0.000001", wantRetain: "0",
		},
		{
			name:      "a threshold finer than the token can hold",
			namespace: "tron", standard: models.AssetStandardTronTRC20, decimals: &six,
			minimum: "0.0000001", retain: "0", wantErr: "precision",
		},
		{
			name:      "a retain amount finer than the token can hold",
			namespace: "eip155", standard: models.AssetStandardEVMERC20, decimals: &six,
			minimum: "1", retain: "0.0000001", wantErr: "precision",
		},
		{
			name:      "an eighteen-decimal native threshold",
			namespace: "eip155", standard: models.AssetStandardNative, decimals: &eighteen,
			minimum: "0.001", retain: "0", wantMinimum: "0.001", wantRetain: "0",
		},
		{
			name:      "a token standard on the wrong family",
			namespace: "eip155", standard: models.AssetStandardTronTRC20, decimals: &six,
			minimum: "1", retain: "0", wantErr: "not sweepable",
		},
		{
			// xrpl_decimal amounts carry no decimals, so no sweep item can ever be made.
			name:      "an XRPL issued currency",
			namespace: "xrpl", standard: models.AssetStandardXRPLIssued, decimals: nil,
			minimum: "1", retain: "0", wantErr: "not sweepable",
		},
		{
			// Transfer hooks and fees make the arriving amount differ from the amount planned.
			name:      "a Token-2022 mint",
			namespace: "solana", standard: models.AssetStandardSolanaToken2022, decimals: &six,
			minimum: "1", retain: "0", wantErr: "not sweepable",
		},
		{
			// Bitcoin sweeps on BITCOIN_SWEEP_MINIMUM_SAT, not on these rows.
			name:      "a Bitcoin network",
			namespace: "bip122", standard: models.AssetStandardNative, decimals: &six,
			minimum: "1", retain: "0", wantErr: "not supported",
		},
		{
			name:      "a zero threshold",
			namespace: "tron", standard: models.AssetStandardNative, decimals: &six,
			minimum: "0", retain: "0", wantErr: "positive",
		},
		{
			name:      "a negative retain",
			namespace: "tron", standard: models.AssetStandardNative, decimals: &six,
			minimum: "1", retain: "-1", wantErr: "non-negative",
		},
		{
			name:      "text that is not an amount",
			namespace: "tron", standard: models.AssetStandardNative, decimals: &six,
			minimum: "one", retain: "0", wantErr: "positive",
		},
		{
			// The cluster refuses every sweep that leaves the wallet rent-paying.
			name:      "a Solana native retain below the rent-exempt minimum",
			namespace: "solana", standard: models.AssetStandardNative, decimals: &nine,
			minimum: "0.000000001", retain: "0.0005", wantErr: "at least 0.00089088 SOL, the rent-exempt minimum",
		},
		{
			name:      "a Solana native retain a lamport below the rent-exempt minimum",
			namespace: "solana", standard: models.AssetStandardNative, decimals: &nine,
			minimum: "0.000000001", retain: "0.000890879", wantErr: "rent-exempt minimum",
		},
		{
			name:      "a Solana native retain at the rent-exempt minimum",
			namespace: "solana", standard: models.AssetStandardNative, decimals: &nine,
			minimum: "0.000000001", retain: "0.00089088", wantMinimum: "0.000000001", wantRetain: "0.00089088",
		},
		{
			name:      "a Solana native retain of nothing",
			namespace: "solana", standard: models.AssetStandardNative, decimals: &nine,
			minimum: "0.000000001", retain: "0", wantMinimum: "0.000000001", wantRetain: "0",
		},
		{
			// A token account's rent is not the token's amount.
			name:      "an SPL retain below the SOL rent-exempt minimum",
			namespace: "solana", standard: models.AssetStandardSolanaSPL, decimals: &six,
			minimum: "1", retain: "0.0005", wantMinimum: "1", wantRetain: "0.0005",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			minimum, retain, err := ValidateEnteredPolicy(
				test.namespace, test.standard, test.decimals, test.minimum, test.retain)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("err = %v, want a refusal naming %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("a policy the lane would plan was refused: %v", err)
			}
			if minimum != test.wantMinimum || retain != test.wantRetain {
				t.Fatalf("amounts = (%s, %s), want (%s, %s)",
					minimum, retain, test.wantMinimum, test.wantRetain)
			}

			// Built as the loader builds it and resolved as a claim does: what this accepts, the lane accepts.
			policy := AssetPolicy{
				Namespace: test.namespace, AssetKey: "native",
				MinimumSweepAmount: minimum, RetainAmount: retain,
				ObservationMaxAge:    DefaultObservationMaxAge,
				ReferenceMaxBlockGap: TronReferenceMaxBlockGap,
				ProviderQuoteMaxAge:  DefaultProviderQuoteMaxAge,
			}
			if err := policy.validateAsset(test.standard, test.decimals); err != nil {
				t.Fatalf("accepted here but the claim would skip it: %v", err)
			}
			if _, err := canonicalPolicyAmount(minimum); err != nil {
				t.Fatalf("accepted here but NewPolicySet would refuse %q: %v", minimum, err)
			}
		})
	}
}

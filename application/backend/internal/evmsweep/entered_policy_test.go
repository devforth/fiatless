package evmsweep

import (
	"strings"
	"testing"

	"fiatless/internal/models"
)

// Every refused case is one the lane would otherwise skip in silence at claim time.
func TestValidateEnteredPolicyRefusesWhatTheLaneWouldSkipInSilence(t *testing.T) {
	six, eighteen := 6, 18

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
			// On the bound: exactly six decimals on a six-decimal token.
			name:      "a threshold at the token's own precision",
			namespace: "tron", standard: models.AssetStandardTronTRC20, decimals: &six,
			minimum: "0.000001", retain: "0", wantMinimum: "0.000001", wantRetain: "0",
		},
		{
			// One digit past the bound. The lane would skip this at claim time.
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
			// A TRC-20 cannot be swept on EVM: the plan would encode the wrong
			// transfer against a non-contract.
			name:      "a token standard on the wrong family",
			namespace: "eip155", standard: models.AssetStandardTronTRC20, decimals: &six,
			minimum: "1", retain: "0", wantErr: "not sweepable",
		},
		{
			// amount_model xrpl_decimal with no decimals: no sweep item can ever
			// be made from one.
			name:      "an XRPL issued currency",
			namespace: "xrpl", standard: models.AssetStandardXRPLIssued, decimals: nil,
			minimum: "1", retain: "0", wantErr: "not sweepable",
		},
		{
			// Transfer hooks and fees: the amount that arrives is not the amount
			// sent, and a plan is built from the amount it expects to move.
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

			// The whole point: what this accepts, the lane accepts. Built the
			// way the loader builds it, resolved the way a claim resolves it.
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

package sweeps

import (
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

func TestValidateEnteredPolicyRefusesWhatTheLaneWouldSkipInSilence(t *testing.T) {
	t.Parallel()
	zero, six, nine, eighteen, pastTheSchema := 0, 6, 9, 18, 256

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
			name:      "an ERC-20 on Tron",
			namespace: "tron", standard: models.AssetStandardEVMERC20, decimals: &six,
			minimum: "1", retain: "0", wantErr: "not sweepable",
		},
		{
			// TRC-10 has its own message type and no encoder, so its plan would reach the signer unserializable.
			name:      "a TRC-10 token",
			namespace: "tron", standard: models.AssetStandardTronTRC10, decimals: &six,
			minimum: "1", retain: "0", wantErr: "not sweepable",
		},
		{
			name:      "an amount past 256 bits",
			namespace: "eip155", standard: models.AssetStandardNative, decimals: &zero,
			minimum: "115792089237316195423570985008687907853269984665640564039457584007913129639936",
			retain:  "0", wantErr: "exceeds EVM uint256",
		},
		{
			name:      "decimals past the schema's 255",
			namespace: "eip155", standard: models.AssetStandardNative, decimals: &pastTheSchema,
			minimum: "1", retain: "0", wantErr: "bounded decimals",
		},
		{
			name:      "an asset with no decimals",
			namespace: "eip155", standard: models.AssetStandardNative, decimals: nil,
			minimum: "1", retain: "0", wantErr: "bounded decimals",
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
			name:      "a Solana native retain below the floor that covers the rent-exempt minimum",
			namespace: "solana", standard: models.AssetStandardNative, decimals: &nine,
			minimum: "0.000000001", retain: "0.0005", wantErr: "at least 0.00089088 SOL, which covers the rent-exempt",
		},
		{
			name:      "a Solana native retain a lamport below the floor",
			namespace: "solana", standard: models.AssetStandardNative, decimals: &nine,
			minimum: "0.000000001", retain: "0.000890879", wantErr: "rent-exempt minimum",
		},
		{
			name:      "a Solana native retain at the floor",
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

			// Scaled as the planner scales them: what this accepts, a pass plans with.
			for _, amount := range []string{minimum, retain} {
				if _, err := PolicyAmountAtomic(amount, *test.decimals); err != nil {
					t.Fatalf("accepted here but a pass would skip %q: %v", amount, err)
				}
			}
		})
	}
}

// A policy amount scales by an asset's 0 to 255 decimals only: 2^32+6 would wrap to 6.
func TestPolicyAmountDecimalsOutsideTheirRangeAreRefused(t *testing.T) {
	t.Parallel()
	for decimals, want := range map[int]error{6: nil, -1: ErrPolicyUnavailable, 256: ErrPolicyUnavailable, 1<<32 + 6: ErrPolicyUnavailable} {
		if _, err := PolicyAmountAtomic("1", decimals); !errors.Is(err, want) {
			t.Errorf("%d decimals: %v, want %v", decimals, err, want)
		}
	}
}

package evmsweep

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestSweepSettlementSenderMatchesIsFamilyAware is the regression for the
// comparison that stood between a broadcast leg and its fee being charged.
//
// It was strings.EqualFold. That is the right equality on EVM and the wrong one
// on Tron, where base58check makes case meaning: the two Tron spellings below
// are two different addresses, and folding them together settles a leg against a
// sender that is not the source it was planned and signed for. EqualFold is
// symmetric, so it never reports that as a failure — it simply asserts less than
// the check was written to assert.
func TestSweepSettlementSenderMatchesIsFamilyAware(t *testing.T) {
	const (
		tronSource  = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
		tronFolded  = "tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t"
		evmSource   = "0xab5801a7d398351b8be11c439e05c5b3259aec9b"
		evmChecksum = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"

		solanaTreasury = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
		solanaDeposit  = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
		solanaOther    = "So11111111111111111111111111111111111111112"
	)

	for _, test := range []struct {
		name     string
		protocol string
		sender   string
		source   string
		// feePayer is the leg's DESTINATION address. Every family whose signer
		// pays its own fee ignores it; Solana is the one that does not, and
		// leaving it blank there is what a caller that had not been updated would
		// pass -- so the blank case is asserted too.
		feePayer string
		want     bool
	}{
		{
			name:     "tron sender differing only in case is a different address",
			protocol: TronProfile.Namespace, sender: tronFolded, source: tronSource,
			want: false,
		},
		{
			name:     "tron sender byte for byte",
			protocol: TronProfile.Namespace, sender: tronSource, source: tronSource,
			want: true,
		},
		{
			// The legitimate EVM match the fold exists for: the source is stored
			// lowercase and a node may answer with the checksummed spelling.
			//
			// The protocol here is the literal the column actually holds --
			// ck_evm_sweep_signed_intents_protocol admits ('evm','tron') -- and NOT
			// EIP155Profile.Namespace, which is 'eip155'. Writing the namespace here
			// would test a value this argument never receives, and the real one
			// would refuse every EVM leg with nothing failing.
			name:     "evm sender in its checksummed spelling",
			protocol: "evm", sender: evmChecksum, source: evmSource,
			want: true,
		},
		{
			name:     "evm sender that is another address",
			protocol: "evm",
			sender:   "0x0000000000000000000000000000000000000001", source: evmSource,
			want: false,
		},
		{
			// Whitespace is the scanner's, not the address's: chain_transactions
			// only CHECKs that the trimmed sender is non-empty.
			name:     "tron sender with the scanner's whitespace",
			protocol: TronProfile.Namespace, sender: "  " + tronSource + " ",
			source: tronSource, want: true,
		},
		{
			// An unknown family must refuse rather than pick a fold. Guessing here
			// is guessing which of two different addresses the money went to.
			name:     "unknown protocol refuses instead of guessing the fold",
			protocol: "bip122", sender: tronSource, source: tronSource,
			want: false,
		},
		{
			// THE ONE THAT WOULD HAVE STRANDED EVERY SOLANA SWEEP.
			//
			// A Solana transaction names no sender. The decoder records message
			// account zero -- the FEE PAYER -- and on a consolidation that is the
			// treasury, not the deposit wallet whose tokens moved. Compared against
			// the source these are two correct, different addresses, and the leg
			// fails settlement as an ordinary conflict: hold active forever, item
			// pinned on the address lane, and a lane that reports no work.
			name:     "solana sender is the fee payer, which is the treasury",
			protocol: SolanaProfile.Namespace,
			sender:   solanaTreasury, source: solanaDeposit, feePayer: solanaTreasury,
			want: true,
		},
		{
			name:     "solana sender that is the source is not the fee payer",
			protocol: SolanaProfile.Namespace,
			sender:   solanaDeposit, source: solanaDeposit, feePayer: solanaTreasury,
			want: false,
		},
		{
			// A caller that was not updated passes nothing here. It must refuse,
			// not fall back to comparing against an empty string -- which every
			// non-empty sender would fail, quietly, in the same way.
			name:     "solana with no fee payer supplied refuses",
			protocol: SolanaProfile.Namespace,
			sender:   solanaTreasury, source: solanaDeposit, feePayer: "",
			want: false,
		},
		{
			// Case is significant on base58, here as on Tron.
			name:     "solana fee payer differing only in case is a different account",
			protocol: SolanaProfile.Namespace,
			sender:   strings.ToLower(solanaTreasury), source: solanaDeposit,
			feePayer: solanaTreasury,
			want:     false,
		},
		{
			name:     "solana sender that is a third account",
			protocol: SolanaProfile.Namespace,
			sender:   solanaOther, source: solanaDeposit, feePayer: solanaTreasury,
			want: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := sweepSettlementSenderMatches(
				test.protocol, test.sender, test.source, test.feePayer,
			); got != test.want {
				t.Fatalf("sender match = %v, want %v", got, test.want)
			}
		})
	}
}

// TestObservationSessionTreasuryComparesExactly guards the last address
// comparison in this package that folded case.
//
// A planning session's treasury is re-read under lock and compared against the
// one the claim was taken with, so a mid-flight treasury change fails the claim
// instead of planning money to the old address. strings.EqualFold made that
// check blind to exactly the difference that matters on Tron: two base58check
// spellings differing only in case are two different treasuries, and calling
// them the same session sends the sweep to whichever one is stale.
func TestObservationSessionTreasuryComparesExactly(t *testing.T) {
	base := planningSessionRow{
		SessionID:    uuid.New(),
		ProjectID:    uuid.New(),
		BlockchainID: uuid.New(),
		ChainAssetID: uuid.New(),
		// A future revision would also break equality, so both fixtures hold the
		// same one: the treasury has to be what decides this.
		AllowlistRevision: 7,
		SweepPolicyDigest: "digest",
		TreasuryAddress:   "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		PlanningCutoffAt:  time.Unix(1_700_000_000, 0).UTC(),
	}
	if !sameNativeObservationSession(base, base) {
		t.Fatal("a session stopped matching itself")
	}

	refolded := base
	refolded.TreasuryAddress = "tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t"
	if sameNativeObservationSession(base, refolded) {
		t.Fatal("two Tron treasuries differing only in case were treated as one session")
	}
}

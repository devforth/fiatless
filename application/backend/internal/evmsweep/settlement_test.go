package evmsweep

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// EqualFold suits EVM only: base58check spellings that differ in case are different addresses.
func TestSweepSettlementSenderMatchesIsFamilyAware(t *testing.T) {
	t.Parallel()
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
		// feePayer is the leg's destination; only Solana uses it.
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
			// The source is stored lowercase and a node may answer checksummed. "evm" is the
			// column's literal (ck_evm_sweep_signed_intents_protocol), not the namespace "eip155".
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
			// chain_transactions only CHECKs the trimmed sender, so it may carry whitespace.
			name:     "tron sender with the scanner's whitespace",
			protocol: TronProfile.Namespace, sender: "  " + tronSource + " ",
			source: tronSource, want: true,
		},
		{
			name:     "unknown protocol refuses instead of guessing the fold",
			protocol: "bip122", sender: tronSource, source: tronSource,
			want: false,
		},
		{
			// A Solana transaction names no sender: the decoder records account zero, the fee payer, which is the treasury.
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
			name:     "solana with no fee payer supplied refuses",
			protocol: SolanaProfile.Namespace,
			sender:   solanaTreasury, source: solanaDeposit, feePayer: "",
			want: false,
		},
		{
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

// Two base58check treasuries differing only in case are different; folding would sweep to a stale one.
func TestObservationSessionTreasuryComparesExactly(t *testing.T) {
	t.Parallel()
	base := planningSessionRow{
		SessionID:    uuid.New(),
		BlockchainID: uuid.New(),
		ChainAssetID: uuid.New(),
		// Same revision in both, so only the treasury decides.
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

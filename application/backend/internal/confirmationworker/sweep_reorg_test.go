package confirmationworker

import (
	"testing"

	"fiatless/internal/models"
)

// Some cases are unreachable today; the classifier stays exhaustive so it fails closed if one appears.
func TestSweepReappearanceDivergenceClassifies(t *testing.T) {
	const (
		hash   = "0xabc"
		sender = "0xab5801a7d398351b8be11c439e05c5b3259aec9b"
	)
	base := models.EVMSweepCanonicalReorgCase{TxHash: hash, SourceAddress: sender}
	succeeded, failed := true, false
	otherSender := "0x0000000000000000000000000000000000000001"
	matchingSender := sender
	// The checksummed spelling of the same EVM address; ingestion stores lowercase.
	checksummedSender := "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"

	for _, test := range []struct {
		name        string
		transaction models.ChainTransaction
		want        string
	}{
		{
			name: "exact same transaction",
			transaction: models.ChainTransaction{
				TxHash: hash, Succeeded: &succeeded, SenderAddress: &matchingSender,
			},
			want: "",
		},
		{
			name: "checksummed spelling of the same EVM sender",
			transaction: models.ChainTransaction{
				TxHash: hash, Succeeded: &succeeded, SenderAddress: &checksummedSender,
			},
			want: "",
		},
		{
			name: "different hash",
			transaction: models.ChainTransaction{
				TxHash: "0xdef", Succeeded: &succeeded, SenderAddress: &matchingSender,
			},
			want: "reappeared_hash_mismatch",
		},
		{
			name: "unknown outcome",
			transaction: models.ChainTransaction{
				TxHash: hash, SenderAddress: &matchingSender,
			},
			want: "reappeared_outcome_unknown",
		},
		{
			name: "failed outcome",
			transaction: models.ChainTransaction{
				TxHash: hash, Succeeded: &failed, SenderAddress: &matchingSender,
			},
			want: "reappeared_transaction_failed",
		},
		{
			name: "foreign sender",
			transaction: models.ChainTransaction{
				TxHash: hash, Succeeded: &succeeded, SenderAddress: &otherSender,
			},
			want: "reappeared_sender_mismatch",
		},
		{
			name: "missing sender",
			transaction: models.ChainTransaction{
				TxHash: hash, Succeeded: &succeeded,
			},
			want: "reappeared_sender_mismatch",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			transaction := test.transaction
			if got := sweepReappearanceDivergence(base, &transaction); got != test.want {
				t.Fatalf("divergence = %q, want %q", got, test.want)
			}
		})
	}
}

// Both directions: Tron case differences must park, checksummed EVM spellings must not.
func TestSweepReappearanceRefusesACaseFoldedTronSender(t *testing.T) {
	const (
		hash        = "0x" + "ab" + "cd0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"
		tronSource  = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
		tronFolded  = "tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t"
		evmSource   = "0xab5801a7d398351b8be11c439e05c5b3259aec9b"
		evmChecksum = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	)
	succeeded := true

	for _, test := range []struct {
		name   string
		source string
		sender string
		want   string
	}{
		{"tron sender differing only in case", tronSource, tronFolded, "reappeared_sender_mismatch"},
		{"tron sender byte for byte", tronSource, tronSource, ""},
		{"evm sender in its checksummed spelling", evmSource, evmChecksum, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			sender := test.sender
			reorgCase := models.EVMSweepCanonicalReorgCase{
				TxHash: hash, SourceAddress: test.source,
			}
			transaction := models.ChainTransaction{
				TxHash: hash, Succeeded: &succeeded, SenderAddress: &sender,
			}
			if got := sweepReappearanceDivergence(reorgCase, &transaction); got != test.want {
				t.Fatalf("divergence = %q, want %q", got, test.want)
			}
		})
	}
}

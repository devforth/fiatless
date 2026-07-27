package confirmationworker

import (
	"testing"

	"fiatless/internal/models"
)

// TestSweepReappearanceDivergenceClassifies pins the rule that decides whether a
// reappeared transaction may resolve a sweep automatically.
//
// Several of these cases cannot be produced by the current ingestion path — a
// receipt outcome is immutable once known, so the same hash cannot come back
// with a different result. The classifier is still exhaustive on purpose: it is
// the last check before an automated path re-settles money, and it must fail
// closed if a future ingestion route ever admits one of these.
func TestSweepReappearanceDivergenceClassifies(t *testing.T) {
	const (
		hash   = "0xabc"
		sender = "0xsource"
	)
	base := models.EVMSweepCanonicalReorgCase{TxHash: hash, SourceAddress: sender}
	succeeded, failed := true, false
	otherSender := "0xsomeoneelse"
	matchingSender := sender
	uppercaseSender := "0xSOURCE"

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
			name: "sender case differs only",
			transaction: models.ChainTransaction{
				TxHash: hash, Succeeded: &succeeded, SenderAddress: &uppercaseSender,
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

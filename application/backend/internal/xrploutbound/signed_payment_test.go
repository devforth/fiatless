package xrploutbound

import (
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"strings"
	"testing"

	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"
	xrpl_wallet "github.com/Peersyst/xrpl-go/xrpl/wallet"
)

// A signer that hands back bytes for something other than what it was asked to sign.
type lyingSigner struct {
	address string
	sign    func(payment map[string]any) (string, string, error)
}

func (s *lyingSigner) Address() string { return s.address }

func (s *lyingSigner) Sign(payment map[string]any) (string, string, error) {
	return s.sign(payment)
}

// One per field the bytes carry; the refusal must name it.
type signedLie struct {
	refusal string
	sign    func(payment map[string]any) (string, string, error)
}

func treasuryWallet(t *testing.T) *xrpl_wallet.Wallet {
	t.Helper()
	wallet, err := xrpl_wallet.FromSeed(treasurySeed, "")
	if err != nil || string(wallet.ClassicAddress) != treasuryAddress {
		t.Fatalf("the genesis seed no longer derives %s: %v", treasuryAddress, err)
	}
	return &wallet
}

func signedWith(
	key *xrpl_wallet.Wallet, edit func(map[string]any),
) func(map[string]any) (string, string, error) {
	return func(payment map[string]any) (string, string, error) {
		lie := maps.Clone(payment)
		edit(lie)
		return key.Sign(lie)
	}
}

func set(field string, value any) func(map[string]any) {
	return func(payment map[string]any) { payment[field] = value }
}

// Every field of the payment asked for, one lie each; a tag can be dropped only where there is one.
func paymentLies(t *testing.T, asked map[string]any) []signedLie {
	t.Helper()
	treasury, stranger := treasuryWallet(t), deterministicWallet(t, 5)
	strangerAddress := string(stranger.ClassicAddress)
	lies := []signedLie{
		{"differ in Account", signedWith(stranger, set("Account", strangerAddress))},
		{"differ in Destination", signedWith(treasury, set("Destination", strangerAddress))},
		{"differ in DestinationTag", signedWith(treasury, set("DestinationTag", uint32(43)))},
		{"differ in Amount", signedWith(treasury, set("Amount", "12500001"))},
		{"differ in Fee", signedWith(treasury, set("Fee", "13"))},
		{"differ in Sequence", signedWith(treasury, set("Sequence", uint32(8)))},
		{"differ in LastLedgerSequence", signedWith(treasury, set("LastLedgerSequence", uint32(1021)))},
		{"differ in TransactionType", signedWith(treasury, set("TransactionType", "CheckCreate"))},
		// tfPartialPayment: the ledger may then deliver less than the Amount.
		{"differ in Flags", signedWith(treasury, set("Flags", uint32(0x00020000)))},
		{"differ in SendMax", signedWith(treasury, set("SendMax", "12500000"))},
		// Edited in place, as an autofilling signer would: the lane must not check the map it handed over.
		{"differ in Destination", func(payment map[string]any) (string, string, error) {
			payment["Destination"] = strangerAddress
			return treasury.Sign(payment)
		}},
		{"SigningPubKey is not the key", signedWith(stranger, func(map[string]any) {})},
		{"TxnSignature does not verify", func(payment map[string]any) (string, string, error) {
			blob, hash := withTrueHash(t, forgedSignature(t, treasury, payment))
			return blob, hash, nil
		}},
	}
	if _, tagged := asked["DestinationTag"]; tagged {
		lies = append(lies, signedLie{"differ in DestinationTag", signedWith(treasury,
			func(payment map[string]any) { delete(payment, "DestinationTag") })})
	}
	if issued, ok := asked["Amount"].(map[string]any); ok {
		for field, value := range map[string]string{
			"currency": "EUR", "issuer": strangerAddress, "value": "9999999999999998",
		} {
			amount := maps.Clone(issued)
			amount[field] = value
			lies = append(lies, signedLie{"differ in Amount", signedWith(treasury, set("Amount", amount))})
		}
	}
	return lies
}

// Honest bytes whose signature is altered in its last digit: still DER, no longer a signature.
func forgedSignature(t *testing.T, key *xrpl_wallet.Wallet, payment map[string]any) string {
	t.Helper()
	blob, _, err := key.Sign(payment)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	fields, err := binarycodec.Decode(blob)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	signature := fields["TxnSignature"].(string)
	last := "1"
	if strings.HasSuffix(signature, "1") {
		last = "2"
	}
	fields["TxnSignature"] = signature[:len(signature)-1] + last
	forged, err := binarycodec.Encode(fields)
	if err != nil {
		t.Fatalf("re-encode the forged signature: %v", err)
	}
	return forged
}

// The hash rippled would report for these bytes.
func withTrueHash(t *testing.T, blob string) (string, string) {
	t.Helper()
	hash, err := HashSignedBlob(mustHex(t, blob))
	if err != nil {
		t.Fatalf("hash the blob: %v", err)
	}
	return blob, strings.ToUpper(strings.TrimPrefix(hash, "0x"))
}

func mustHex(t *testing.T, blob string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(blob)
	if err != nil {
		t.Fatalf("the blob is not hex: %v", err)
	}
	return raw
}

func TestVerifySignedPaymentRefusesEveryFieldItWasNotAsked(t *testing.T) {
	t.Parallel()
	treasury := treasuryWallet(t)
	for name, asked := range map[string]map[string]any{
		"native": {
			"TransactionType": "Payment", "Account": treasuryAddress,
			"Destination": destinationAddress, "DestinationTag": uint32(42),
			"Amount": "12500000", "Fee": "12",
			"Sequence": uint32(7), "LastLedgerSequence": uint32(1020),
		},
		"issued": {
			"TransactionType": "Payment", "Account": treasuryAddress,
			"Destination": destinationAddress,
			"Amount": map[string]any{
				"currency": "USD", "issuer": issuerAddress, "value": exactIssuedAmount,
			},
			"Fee": "12", "Sequence": uint32(7), "LastLedgerSequence": uint32(1020),
		},
	} {
		t.Run(name, func(t *testing.T) {
			honest, _, err := treasury.Sign(asked)
			if err != nil {
				t.Fatalf("sign the payment asked for: %v", err)
			}
			if err := VerifySignedPayment(mustHex(t, honest), asked); err != nil {
				t.Fatalf("the bytes of the payment asked for were refused: %v", err)
			}
			for _, lie := range paymentLies(t, asked) {
				blob, _, err := lie.sign(maps.Clone(asked))
				if err != nil {
					t.Fatalf("sign the lie refused with %q: %v", lie.refusal, err)
				}
				err = VerifySignedPayment(mustHex(t, blob), asked)
				if !errors.Is(err, ErrSignedPaymentMismatch) || !strings.Contains(err.Error(), lie.refusal) {
					t.Errorf("a lie that should be refused with %q: %v", lie.refusal, err)
				}
			}
		})
	}
	err := VerifySignedPayment([]byte{0x12, 0x00, 0x00, 0xff}, map[string]any{})
	if !errors.Is(err, ErrSignedPaymentMismatch) {
		t.Fatalf("bytes that are no XRPL transaction: %v, want a refusal", err)
	}
}

// Through the lane's own entry point: each lie is refused and leaves no intent, hold or sidecar.
func TestAWithdrawalRefusesSignedBytesThatAreNotItsPayment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	// The fixture's withdrawal is native and tagged; that is all the lies need to know.
	asked := map[string]any{"DestinationTag": uint32(42)}
	lies := append(paymentLies(t, asked), signedLie{"does not hash to",
		func(payment map[string]any) (string, string, error) {
			blob, _, err := treasuryWallet(t).Sign(payment)
			return blob, strings.Repeat("AB", 32), err
		}})
	for _, lie := range lies {
		_, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease,
			&lyingSigner{address: treasuryAddress, sign: lie.sign}, f.request(7, 1000))
		if !errors.Is(err, ErrSigningFailed) || !strings.Contains(err.Error(), lie.refusal) {
			t.Fatalf("a lie that should be refused with %q: %v", lie.refusal, err)
		}
		for _, table := range []string{"signed_transaction_intents", "xrpl_transaction_intents"} {
			if got := f.scalar(t, `SELECT count(*)::text FROM `+table+` WHERE withdrawal_id = ?`,
				f.withdrawalID); got != "0" {
				t.Fatalf("the lie refused with %q left %s rows in %s", lie.refusal, got, table)
			}
		}
		if got := f.activeHolds(t); got != "0" {
			t.Fatalf("the lie refused with %q left %s active holds", lie.refusal, got)
		}
	}

	// The same lease then signs, so every refusal above was the bytes, not the fixture.
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("the payment asked for was refused: %v", err)
	}
	derived, err := HashSignedBlob(prepared.Wire())
	if err != nil || derived != prepared.TxHash {
		t.Fatalf("recorded hash %s is not the hash of the recorded bytes %s: %v",
			prepared.TxHash, derived, err)
	}
}

package solanaoutbound

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	bin "github.com/gagliardetto/binary"
	"github.com/gagliardetto/solana-go"
)

// PersistedSweepEvidence is what a database row claims about a consolidation.
// Every field is a claim; the bytes are the only thing that cannot have
// drifted from what was signed.
type PersistedSweepEvidence struct {
	// WireBytes are the exact bytes that were, or may have been, broadcast.
	WireBytes []byte
	// TxHash is the first signature, 0x-prefixed lowercase hex.
	TxHash string
	// SHA256 is the digest recorded beside the bytes.
	SHA256 [sha256.Size]byte
	// FeePayer is the treasury address the sidecar recorded.
	FeePayer string
	// Source is the authority the lane allocated the address lane against.
	Source string
	// Blockhash and LastValidBlockHeight are the replay fence and its horizon.
	Blockhash            string
	LastValidBlockHeight uint64
}

// VerifiedSweep is what the BYTES actually say, once they have been parsed back.
type VerifiedSweep struct {
	FeePayer  string
	Source    string
	Blockhash string
}

// VerifyPersistedSweep re-derives a consolidation from its stored bytes and
// refuses any disagreement with the row. Every column beside the bytes is a
// copy a bug could have written wrong; checking the signatures against the
// message proves the two keys this lane holds authorised exactly this message,
// so the hash settlement joins on is the one the chain carries.
func VerifyPersistedSweep(evidence PersistedSweepEvidence) (VerifiedSweep, error) {
	if len(evidence.WireBytes) == 0 {
		return VerifiedSweep{}, fmt.Errorf("%w: no persisted bytes", ErrInvalidSweep)
	}
	if sha256.Sum256(evidence.WireBytes) != evidence.SHA256 {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted digest does not describe the persisted bytes",
			ErrInvalidSweep)
	}
	transaction, err := solana.TransactionFromDecoder(
		bin.NewBinDecoder(evidence.WireBytes))
	if err != nil || transaction == nil {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted bytes are not a Solana transaction: %v",
			ErrInvalidSweep, err)
	}
	// Exactly two: one means the source's authorisation was dropped, three an
	// instruction needing a key this lane lacks.
	required := int(transaction.Message.Header.NumRequiredSignatures)
	if required != 2 || len(transaction.Signatures) != 2 ||
		len(transaction.Message.AccountKeys) < 2 {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted consolidation carries %d signatures over %d accounts, want 2",
			ErrInvalidSweep, len(transaction.Signatures),
			len(transaction.Message.AccountKeys))
	}
	message, err := transaction.Message.MarshalBinary()
	if err != nil {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted message does not re-serialise: %v", ErrInvalidSweep, err)
	}
	for index := 0; index < required; index++ {
		account := transaction.Message.AccountKeys[index]
		if !transaction.Signatures[index].Verify(account, message) {
			return VerifiedSweep{}, fmt.Errorf(
				"%w: the persisted signature for %s does not verify",
				ErrInvalidSweep, account)
		}
	}
	// Account key zero is the fee payer, by the protocol's rule.
	feePayer := transaction.Message.AccountKeys[0].String()
	// Index 1 is the authority only because the count was pinned at two:
	// required signers come first, so the signer set is {0, 1}.
	source := transaction.Message.AccountKeys[1].String()

	hash := "0x" + hex.EncodeToString(transaction.Signatures[0][:])
	if evidence.TxHash != hash {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted hash is not the first signature of the persisted bytes",
			ErrInvalidSweep)
	}
	if evidence.FeePayer != "" && evidence.FeePayer != feePayer {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted fee payer %q is not account zero %q",
			ErrInvalidSweep, evidence.FeePayer, feePayer)
	}
	if evidence.Source != "" && evidence.Source != source {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted authority %q did not sign these bytes (%q did)",
			ErrInvalidSweep, evidence.Source, source)
	}
	blockhash := transaction.Message.RecentBlockhash.String()
	if evidence.Blockhash != "" && evidence.Blockhash != blockhash {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted blockhash %q is not the one signed (%q)",
			ErrInvalidSweep, evidence.Blockhash, blockhash)
	}
	// The horizon is not in the bytes, so only its presence can be checked; it
	// is the one fact the expired-unsent proof needs that the bytes cannot supply.
	if evidence.LastValidBlockHeight == 0 {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted consolidation pins no blockhash horizon, so a "+
				"non-inclusion could never be proved", ErrInvalidSweep)
	}
	return VerifiedSweep{FeePayer: feePayer, Source: source, Blockhash: blockhash}, nil
}

package solanaoutbound

import (
	"crypto/sha256"
	"fmt"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"

	bin "github.com/gagliardetto/binary"
	"github.com/gagliardetto/solana-go"
)

// Every field is a claim; only the bytes cannot have drifted from what was signed.
type PersistedSweepEvidence struct {
	WireBytes []byte
	// First signature, as ingestion spells it (base58).
	TxHash               string
	SHA256               [sha256.Size]byte
	FeePayer             string
	Source               string
	Blockhash            string
	LastValidBlockHeight uint64
}

type VerifiedSweep struct {
	FeePayer  string
	Source    string
	Blockhash string
}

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
	// Exactly two: one drops the source's authorisation, three needs a key this lane lacks.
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
	// Index 1 is the authority only because signers come first and the count is pinned at two.
	source := transaction.Message.AccountKeys[1].String()

	hash, err := chainsolana.NormalizeSignature(transaction.Signatures[0].String())
	if err != nil || evidence.TxHash != hash {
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
	// The horizon is not in the bytes, so only its presence can be checked.
	if evidence.LastValidBlockHeight == 0 {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted consolidation pins no blockhash horizon, so a "+
				"non-inclusion could never be proved", ErrInvalidSweep)
	}
	return VerifiedSweep{FeePayer: feePayer, Source: source, Blockhash: blockhash}, nil
}

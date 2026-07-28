package solanaoutbound

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	bin "github.com/gagliardetto/binary"
	"github.com/gagliardetto/solana-go"
)

// PersistedSweepEvidence is what a database row claims about a consolidation it
// stored.
//
// Every field is a CLAIM, not a fact: the row is what recovery reads after a
// crash, and the whole point of verifying is that the bytes are the only thing
// that cannot have drifted from what was signed.
type PersistedSweepEvidence struct {
	// WireBytes are the exact bytes that were, or may have been, broadcast.
	WireBytes []byte
	// TxHash is the deployment's ONE spelling of the identity: the first
	// signature, 0x-prefixed lowercase hex, 128 characters.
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
// refuses any disagreement with the row that stored them.
//
// # Why this is not "trust the row"
//
// A crashed-after-send recovery has to decide whether the transaction it is
// looking at is the one this lane signed, and every column beside the bytes is a
// denormalised copy that a bug could have written wrong. Parsing the bytes and
// checking the signatures against the message is the only step that cannot be
// satisfied by a row describing a transaction nobody signed.
//
// The signature check in particular is what makes recovery EXACT rather than
// plausible: it proves the two keys this lane holds authorised precisely this
// message, so the first signature really is this transaction's identity on the
// cluster, and the hash the settlement path joins on is the hash the chain
// will carry.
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
	// Exactly two. One would mean the deposit wallet's authorisation was dropped
	// — a transaction the treasury paid for and nobody authorised — and three
	// would mean an instruction needing a key this lane does not hold.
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
	// Account key ZERO is the fee payer. That is the protocol's rule, not this
	// code's convention, and it is why the treasury signs first.
	feePayer := transaction.Message.AccountKeys[0].String()
	// The authority is the other required signer, and index 1 is it BECAUSE the
	// count was pinned at two above: a Solana message puts every required signer
	// first, so with exactly two of them the signer set is {0, 1} and zero is
	// taken. This index would be an assumption without that check, and a wrong
	// one the moment a third signer appeared.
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
	// The horizon is NOT in the bytes — a Solana message carries the blockhash
	// and says nothing about when it stops being accepted — so it can only be
	// checked for presence here. That is precisely why it is a typed column: it
	// is the one fact the expired-unsent proof needs and the bytes cannot supply.
	if evidence.LastValidBlockHeight == 0 {
		return VerifiedSweep{}, fmt.Errorf(
			"%w: the persisted consolidation pins no blockhash horizon, so a "+
				"non-inclusion could never be proved", ErrInvalidSweep)
	}
	return VerifiedSweep{FeePayer: feePayer, Source: source, Blockhash: blockhash}, nil
}

package xrploutbound

import (
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
)

// transactionIDPrefix is the XRP Ledger's hash prefix for a SIGNED transaction's
// id: the four bytes 'TXN\0', 0x54584E00.
//
// XRPL domain-separates every hash it computes by prefixing the serialization
// with a four-byte tag, so the same bytes hashed under a different prefix
// produce a different digest. Using the wrong one here would not fail loudly --
// it would produce a well-formed 64-character hash that no ledger has ever seen,
// and a settlement joining on it would never find its own transaction.
var transactionIDPrefix = [4]byte{0x54, 0x58, 0x4E, 0x00}

// ErrBlobHashMismatch means the persisted bytes do not hash to the persisted
// transaction id.
var ErrBlobHashMismatch = errors.New("XRPL signed blob does not hash to its recorded transaction id")

// HashSignedBlob derives a signed transaction's id from its own bytes.
//
// # Why this exists when the SDK already returns a hash
//
// Because the SDK's hash and the stored bytes are two separate columns, and
// nothing else proves they describe the same transaction. Every other chain's
// sweep lane re-derives its identifier from the persisted bytes on the replay
// path -- tronoutbound.VerifyPersistedSignedTransaction and
// solanaoutbound.VerifyPersistedSweep both do -- and without this XRPL would be
// the one family where a crash recovery re-broadcasts bytes it has only the
// row's own word for.
//
// The digest is SHA-512Half: the first 32 bytes of SHA-512 over the prefix
// followed by the serialization. Half of SHA-512 rather than SHA-256, which is a
// protocol choice and not an implementation shortcut -- taking SHA-256 here
// would produce the wrong id for every transaction.
//
// The result is 0x-prefixed lowercase hex, this deployment's ONE spelling.
// rippled answers in uppercase bare hex; recording that form would let one
// transaction exist under two identities.
func HashSignedBlob(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", errors.New("XRPL signed blob is empty")
	}
	digest := sha512.New()
	digest.Write(transactionIDPrefix[:])
	digest.Write(raw)
	sum := digest.Sum(nil)
	return "0x" + hex.EncodeToString(sum[:32]), nil
}

// RequireBlobHash proves persisted bytes and a persisted transaction id are the
// same transaction.
//
// It compares against the NORMALIZED form on both sides, so a caller holding
// rippled's uppercase bare hex and a caller holding this deployment's 0x-hex get
// the same answer rather than a spurious mismatch.
func RequireBlobHash(raw []byte, txHash string) error {
	derived, err := HashSignedBlob(raw)
	if err != nil {
		return err
	}
	if derived != NormalizeHash(txHash) {
		return fmt.Errorf("%w: the bytes hash to %s", ErrBlobHashMismatch, derived)
	}
	return nil
}

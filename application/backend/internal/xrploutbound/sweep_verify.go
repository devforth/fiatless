package xrploutbound

import (
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
)

// transactionIDPrefix is XRPL's hash prefix for a signed transaction id, 'TXN\0'.
// The wrong prefix yields a well-formed hash that no ledger has ever seen.
var transactionIDPrefix = [4]byte{0x54, 0x58, 0x4E, 0x00}

// ErrBlobHashMismatch means the persisted bytes do not hash to the persisted
// transaction id.
var ErrBlobHashMismatch = errors.New("XRPL signed blob does not hash to its recorded transaction id")

// HashSignedBlob derives a signed transaction's id from its own bytes:
// SHA-512Half (the first 32 bytes of SHA-512) over the prefix and the
// serialization, rendered 0x-prefixed lowercase. It proves the stored bytes and
// the stored hash describe one transaction before a replay rebroadcasts them.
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
// same transaction, comparing the normalized spelling on both sides.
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

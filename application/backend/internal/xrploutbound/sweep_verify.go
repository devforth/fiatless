package xrploutbound

import (
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// XRPL's signed-transaction hash prefix, 'TXN\0'.
var transactionIDPrefix = [4]byte{0x54, 0x58, 0x4E, 0x00}

var ErrBlobHashMismatch = errors.New("XRPL signed blob does not hash to its recorded transaction id")

// SHA-512Half (first 32 bytes of SHA-512) over the prefix and the serialization.
func HashSignedBlob(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", errors.New("XRPL signed blob is empty")
	}
	digest := sha512.New()
	digest.Write(transactionIDPrefix[:])
	digest.Write(raw)
	sum := digest.Sum(nil)
	return strings.ToUpper(hex.EncodeToString(sum[:32])), nil
}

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

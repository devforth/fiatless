package tron

import (
	"fmt"
	"slices"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/api"

	"github.com/ethereum/go-ethereum/crypto"
)

// SignerOf is the address whose key signed digest, a transaction's id: r, s and a recovery id of 0 to 3.
func SignerOf(digest, signature []byte) (string, error) {
	publicKey, err := crypto.Ecrecover(digest, signature)
	if err != nil {
		return "", fmt.Errorf("the signature does not recover: %w", err)
	}
	digested := crypto.Keccak256(publicKey[1:])
	signer, err := tronaddress.NewTronAddressFromBytes(append([]byte{0x41}, digested[len(digested)-20:]...))
	if err != nil {
		return "", fmt.Errorf("the recovered address is invalid: %w", err)
	}
	return signer.String(), nil
}

// Who signed a transaction, each recovered from a signature, and the account it says it acts for: "" when a signature
// is missing or does not recover, or no body java-tron reads names that account.
func signedBy(transaction *api.TransactionExtention) (signers []string, sender string) {
	signatures := transaction.GetTransaction().GetSignature()
	if contracts := transaction.GetTransaction().GetRawData().GetContract(); len(contracts) > 0 && len(signatures) > 0 {
		sender, _ = ownerAddressOf(contracts[0])
	}
	for _, signature := range signatures {
		signer, err := SignerOf(transaction.GetTxid(), asJavaReads(signature))
		if err != nil {
			sender = ""
			continue
		}
		signers = append(signers, signer)
	}
	return signers, sender
}

// By java-tron's own rule (ECKey.signatureToKeyBytes) only a signature's first 65 bytes count, and its last may be 0 to
// 7 or 27 to 34.
func asJavaReads(signature []byte) []byte {
	if len(signature) < crypto.SignatureLength {
		return signature
	}
	signature = slices.Clone(signature[:crypto.SignatureLength])
	id := &signature[crypto.RecoveryIDOffset]
	if *id >= 27 {
		*id -= 27
	}
	if *id <= 7 {
		*id &= 3
	}
	return signature
}

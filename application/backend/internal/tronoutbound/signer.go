package tronoutbound

import (
	"crypto/ecdsa"
	"errors"
	"fmt"

	"fiatless/pkg/blockchains/tron/address"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/secp256k1"
)

// KeySigner signs a Tron transaction id with a locally held key. It does not
// reuse the wallet's SignTransaction, which hashes its input: the builder
// already computed the id, and hashing again would sign a digest no node checks.
type KeySigner struct {
	key     *ecdsa.PrivateKey
	address string
}

func NewKeySigner(key *ecdsa.PrivateKey) (*KeySigner, error) {
	if key == nil {
		return nil, errors.New("Tron signer requires a private key")
	}
	derived, err := address.NewTronAddressFromPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("derive Tron signer address: %w", err)
	}
	// String(), not Base58(): only String() carries the base58check checksum the ledger stores.
	return &KeySigner{key: key, address: derived.String()}, nil
}

func (s *KeySigner) Address() string {
	if s == nil {
		return ""
	}
	return s.address
}

func (s *KeySigner) Sign(digest []byte) ([]byte, error) {
	if s == nil || s.key == nil {
		return nil, errors.New("Tron signer is not initialized")
	}
	if len(digest) != 32 {
		return nil, fmt.Errorf("Tron digest is %d bytes, want 32", len(digest))
	}
	return secp256k1.Sign(digest, crypto.FromECDSA(s.key))
}

var _ Signer = (*KeySigner)(nil)

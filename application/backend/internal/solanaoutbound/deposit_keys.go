package solanaoutbound

import (
	"context"
	"crypto/ed25519"
	"errors"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	keywallet "github.com/devforth/fiatless/application/backend/pkg/wallet"

	"github.com/google/uuid"
)

// A network's deposit keys: each re-derived at its recorded path and refused unless it holds the recorded address.
type DepositKeys struct {
	outbound.Redacted
	keyGenerator *keywallet.SLIP10Ed25519KeyGenerator
}

// One deposit wallet's signer, named by its wallet in signed_transaction_intents.
type DepositSigner struct {
	outbound.Redacted
	*KeySigner
	reference string
}

func (signer DepositSigner) KeyReference() string { return signer.reference }

func NewDepositKeys(keyGenerator *keywallet.SLIP10Ed25519KeyGenerator) (*DepositKeys, error) {
	if keyGenerator == nil {
		return nil, errors.New("Solana deposit keys require a key generator")
	}
	return &DepositKeys{keyGenerator: keyGenerator}, nil
}

// The path is SLIP-10's, hardened at every level, as the wallet manager records it.
func (keys *DepositKeys) Signer(ctx context.Context, key outbound.DepositKey) (DepositSigner, error) {
	if ctx == nil || keys == nil || keys.keyGenerator == nil || key.WalletID == uuid.Nil {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	if err := ctx.Err(); err != nil {
		return DepositSigner{}, err
	}
	index, ok := key.Index(func(index uint32) string {
		return keys.keyGenerator.GetDerivationPath(utils.SolanaCoinType, 0, 0, index)
	})
	if !ok {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	privateKey, derivationErr := keys.keyGenerator.CreateEd25519PrivateKey(utils.SolanaCoinType, 0, 0, index)
	if err := ctx.Err(); err != nil {
		return DepositSigner{}, err
	}
	if derivationErr != nil || len(privateKey) != ed25519.PrivateKeySize {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	signer, err := NewKeySigner(&privateKey)
	// Compared exactly: base58 is case-significant.
	if err != nil || signer.Address() != key.Address {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	return DepositSigner{KeySigner: signer, reference: key.Reference()}, nil
}

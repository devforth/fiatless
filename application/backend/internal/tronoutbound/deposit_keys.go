package tronoutbound

import (
	"context"
	"errors"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	keywallet "github.com/devforth/fiatless/application/backend/pkg/wallet"

	"github.com/google/uuid"
)

// A network's deposit keys: each re-derived at its recorded path and refused unless it holds the recorded address.
type DepositKeys struct {
	outbound.Redacted
	keyGenerator *keywallet.BIPKeyGenerator
}

// One deposit wallet's signer, named by its wallet in signed_transaction_intents.
type DepositSigner struct {
	outbound.Redacted
	*KeySigner
	reference string
}

func (signer DepositSigner) KeyReference() string { return signer.reference }

func NewDepositKeys(keyGenerator *keywallet.BIPKeyGenerator) (*DepositKeys, error) {
	if keyGenerator == nil {
		return nil, errors.New("Tron deposit keys require a key generator")
	}
	return &DepositKeys{keyGenerator: keyGenerator}, nil
}

func (keys *DepositKeys) Signer(ctx context.Context, key outbound.DepositKey) (DepositSigner, error) {
	if ctx == nil || keys == nil || keys.keyGenerator == nil || key.WalletID == uuid.Nil {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	if err := ctx.Err(); err != nil {
		return DepositSigner{}, err
	}
	index, ok := key.Index(func(index uint32) string {
		return keys.keyGenerator.GetDerivationPath(utils.TronCoinType, 0, 0, index)
	})
	if !ok {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	privateKey, derivationErr := keys.keyGenerator.CreatePrivateKey(utils.TronCoinType, 0, 0, index)
	if err := ctx.Err(); err != nil {
		return DepositSigner{}, err
	}
	if derivationErr != nil || privateKey == nil {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	signer, err := NewKeySigner(privateKey)
	// Compared exactly: base58check is case-sensitive.
	if err != nil || signer.Address() != key.Address {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	return DepositSigner{KeySigner: signer, reference: key.Reference()}, nil
}

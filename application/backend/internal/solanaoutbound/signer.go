package solanaoutbound

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
)

// KeySigner signs with the project's Solana account key held in process memory.
type KeySigner struct {
	key     solana.PrivateKey
	address string
}

var ErrInvalidSigner = errors.New("invalid Solana signer")

// NewKeySigner takes the 64-byte expanded ed25519 key — seed followed by public
// key, which is Solana's own encoding and what BaseSolanaWallet stores.
func NewKeySigner(private *ed25519.PrivateKey) (*KeySigner, error) {
	if private == nil || len(*private) != ed25519.PrivateKeySize {
		return nil, ErrInvalidSigner
	}
	key := solana.PrivateKey(*private)
	if key.PublicKey().IsZero() {
		return nil, fmt.Errorf("%w: the key derived no address", ErrInvalidSigner)
	}
	address := key.PublicKey().String()
	return &KeySigner{key: key, address: address}, nil
}

// Address is the base58 pubkey. Case significant.
func (s *KeySigner) Address() string {
	if s == nil {
		return ""
	}
	return s.address
}

// Sign builds and signs a single native transfer.
//
// The plan's From is checked against this key rather than trusted: the store
// took it from the withdrawal's source address, and if the two ever diverged the
// transaction would be signed by an account the ledger does not believe is
// paying, land, and move money the accounting did not attribute to it.
func (s *KeySigner) Sign(plan TransferPlan) (string, string, error) {
	if s == nil || len(s.key) == 0 {
		return "", "", ErrInvalidSigner
	}
	if plan.From != s.address {
		return "", "", fmt.Errorf(
			"%w: the plan pays from %q but this signer holds %q",
			ErrInvalidSigner, plan.From, s.address)
	}
	if plan.Lamports <= 0 {
		return "", "", fmt.Errorf("%w: a positive amount is required", ErrInvalidSigner)
	}
	to, err := solana.PublicKeyFromBase58(plan.To)
	if err != nil {
		return "", "", fmt.Errorf("%w: unusable destination %q: %v",
			ErrInvalidSigner, plan.To, err)
	}
	blockhash, err := solana.HashFromBase58(plan.Blockhash)
	if err != nil {
		return "", "", fmt.Errorf("%w: unusable blockhash: %v", ErrInvalidSigner, err)
	}
	transaction, err := solana.NewTransaction(
		[]solana.Instruction{system.NewTransferInstruction(
			uint64(plan.Lamports), s.key.PublicKey(), to).Build()},
		blockhash, solana.TransactionPayer(s.key.PublicKey()))
	if err != nil {
		return "", "", fmt.Errorf("build the Solana transfer: %w", err)
	}
	signatures, err := transaction.Sign(func(solana.PublicKey) *solana.PrivateKey {
		return &s.key
	})
	if err != nil {
		return "", "", fmt.Errorf("sign the Solana transfer: %w", err)
	}
	if len(signatures) != 1 {
		return "", "", fmt.Errorf(
			"%w: expected one signature, got %d", ErrInvalidSigner, len(signatures))
	}
	raw, err := transaction.MarshalBinary()
	if err != nil {
		return "", "", fmt.Errorf("serialise the Solana transfer: %w", err)
	}
	return base64.StdEncoding.EncodeToString(raw), signatures[0].String(), nil
}

var _ Signer = (*KeySigner)(nil)

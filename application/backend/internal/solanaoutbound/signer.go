package solanaoutbound

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/gagliardetto/solana-go"
	associatedtokenaccount "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
)

type KeySigner struct {
	key     solana.PrivateKey
	address string
}

var ErrInvalidSigner = errors.New("invalid Solana signer")

// Takes the 64-byte expanded ed25519 key (seed then public key), Solana's own encoding.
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

// Base58, case significant.
func (s *KeySigner) Address() string {
	if s == nil {
		return ""
	}
	return s.address
}

// For the two-signer consolidation, which neither signer can build alone.
func (s *KeySigner) SignMessage(message []byte) ([]byte, error) {
	if s == nil || len(s.key) == 0 {
		return nil, ErrInvalidSigner
	}
	if len(message) == 0 {
		return nil, fmt.Errorf("%w: refusing to sign an empty message", ErrInvalidSigner)
	}
	signature, err := s.key.Sign(message)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSigner, err)
	}
	return append([]byte(nil), signature[:]...), nil
}

func AssociatedTokenAccount(owner, mint string) (string, error) {
	ownerKey, err := solana.PublicKeyFromBase58(owner)
	if err != nil {
		return "", fmt.Errorf("unusable token account owner %q: %w", owner, err)
	}
	mintKey, err := solana.PublicKeyFromBase58(mint)
	if err != nil {
		return "", fmt.Errorf("unusable mint %q: %w", mint, err)
	}
	address, _, err := solana.FindAssociatedTokenAddress(ownerKey, mintKey)
	if err != nil {
		return "", fmt.Errorf("derive the associated token account: %w", err)
	}
	return address.String(), nil
}

func (s *KeySigner) Sign(plan TransferPlan) (string, string, error) {
	if s == nil || len(s.key) == 0 {
		return "", "", ErrInvalidSigner
	}
	if plan.From != s.address {
		return "", "", fmt.Errorf(
			"%w: the plan pays from %q but this signer holds %q",
			ErrInvalidSigner, plan.From, s.address)
	}
	transaction, err := transferTransaction(plan)
	if err != nil {
		return "", "", err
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

// The transfer the node runs dry: unsigned, its signature slot zero, as simulation without sigVerify takes it.
func UnsignedTransfer(plan TransferPlan) ([]byte, error) {
	transaction, err := transferTransaction(plan)
	if err != nil {
		return nil, err
	}
	return transaction.MarshalBinary()
}

// Token accounts are re-derived, not trusted: an SPL instruction names accounts, not owners.
func transferTransaction(plan TransferPlan) (*solana.Transaction, error) {
	if plan.Amount == 0 {
		return nil, fmt.Errorf("%w: a positive amount is required", ErrInvalidSigner)
	}
	from, err := solana.PublicKeyFromBase58(plan.From)
	if err != nil {
		return nil, fmt.Errorf("%w: unusable source %q: %v", ErrInvalidSigner, plan.From, err)
	}
	to, err := solana.PublicKeyFromBase58(plan.To)
	if err != nil {
		return nil, fmt.Errorf("%w: unusable destination %q: %v",
			ErrInvalidSigner, plan.To, err)
	}
	blockhash, err := solana.HashFromBase58(plan.Blockhash)
	if err != nil {
		return nil, fmt.Errorf("%w: unusable blockhash: %v", ErrInvalidSigner, err)
	}
	instructions, err := transferInstructions(plan, from, to)
	if err != nil {
		return nil, err
	}
	transaction, err := solana.NewTransaction(instructions, blockhash, solana.TransactionPayer(from))
	if err != nil {
		return nil, fmt.Errorf("build the Solana transfer: %w", err)
	}
	return transaction, nil
}

func transferInstructions(plan TransferPlan, from, to solana.PublicKey) (
	[]solana.Instruction, error,
) {
	if plan.Mint == "" {
		return []solana.Instruction{system.NewTransferInstruction(
			plan.Amount, from, to).Build()}, nil
	}
	mint, err := solana.PublicKeyFromBase58(plan.Mint)
	if err != nil {
		return nil, fmt.Errorf("%w: unusable mint %q: %v", ErrInvalidSigner, plan.Mint, err)
	}
	source, err := tokenAccount(plan.From, plan.Mint, plan.SourceTokenAccount)
	if err != nil {
		return nil, err
	}
	destination, err := tokenAccount(plan.To, plan.Mint, plan.DestinationTokenAccount)
	if err != nil {
		return nil, err
	}

	var instructions []solana.Instruction
	if plan.CreateDestinationAccount {
		// Idempotent: an account created meanwhile is a no-op, not a failed transaction.
		instructions = append(instructions,
			associatedtokenaccount.NewCreateIdempotentInstruction(from, to, mint).Build())
	}
	// TransferChecked: the cluster refuses a transfer whose decimals disagree with the mint.
	instructions = append(instructions, token.NewTransferCheckedInstruction(
		plan.Amount, plan.Decimals, source, mint, destination, from, nil).Build())
	return instructions, nil
}

func tokenAccount(owner, mint, claimed string) (solana.PublicKey, error) {
	derived, err := AssociatedTokenAccount(owner, mint)
	if err != nil {
		return solana.PublicKey{}, fmt.Errorf("%w: %v", ErrInvalidSigner, err)
	}
	if claimed != derived {
		return solana.PublicKey{}, fmt.Errorf(
			"%w: the plan names token account %q for %s, which derives %q",
			ErrInvalidSigner, claimed, owner, derived)
	}
	return solana.MustPublicKeyFromBase58(derived), nil
}

var (
	_ Signer      = (*KeySigner)(nil)
	_ SweepSigner = (*KeySigner)(nil)
)

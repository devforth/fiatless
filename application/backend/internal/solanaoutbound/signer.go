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

// SignMessage produces the raw ed25519 signature over a serialised transaction
// message, which is what the consolidation builder needs and what the cluster
// verifies.
//
// It is separate from Sign because the two lanes need different things from one
// key. A withdrawal signs a whole transaction this type builds and pays for with
// the same key. A consolidation is built with TWO signers — a treasury fee payer
// and a deposit-wallet authority — and neither can build it alone, so the
// building moves out and only this stays. Both go through the same
// solana.PrivateKey, so there is one key-handling path and not two.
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

// AssociatedTokenAccount is the account that holds one mint's balance for one
// owner. It is DERIVED, never chosen: the same (owner, mint) always yields the
// same address, on the cluster and here.
//
// This is exported because two places need the same answer and must not compute
// it differently — the store records it on the immutable intent and the signer
// puts it in the instruction.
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

// Sign builds and signs one transfer — native SOL, or an SPL token with the
// destination's associated token account created alongside it.
//
// The plan's From is checked against this key rather than trusted: the store
// took it from the withdrawal's source address, and if the two ever diverged the
// transaction would be signed by an account the ledger does not believe is
// paying, land, and move money the accounting did not attribute to it. The token
// accounts get the same treatment for a sharper reason — an SPL instruction
// names ACCOUNTS, not owners, so a wrong one sends the right token to the wrong
// holder and every check on the owner addresses still passes.
func (s *KeySigner) Sign(plan TransferPlan) (string, string, error) {
	if s == nil || len(s.key) == 0 {
		return "", "", ErrInvalidSigner
	}
	if plan.From != s.address {
		return "", "", fmt.Errorf(
			"%w: the plan pays from %q but this signer holds %q",
			ErrInvalidSigner, plan.From, s.address)
	}
	if plan.Amount == 0 {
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
	instructions, err := s.instructions(plan, to)
	if err != nil {
		return "", "", err
	}
	transaction, err := solana.NewTransaction(
		instructions, blockhash, solana.TransactionPayer(s.key.PublicKey()))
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

func (s *KeySigner) instructions(plan TransferPlan, to solana.PublicKey) (
	[]solana.Instruction, error,
) {
	if plan.Mint == "" {
		return []solana.Instruction{system.NewTransferInstruction(
			plan.Amount, s.key.PublicKey(), to).Build()}, nil
	}
	mint, err := solana.PublicKeyFromBase58(plan.Mint)
	if err != nil {
		return nil, fmt.Errorf("%w: unusable mint %q: %v", ErrInvalidSigner, plan.Mint, err)
	}
	source, err := s.tokenAccount(plan.From, plan.Mint, plan.SourceTokenAccount)
	if err != nil {
		return nil, err
	}
	destination, err := s.tokenAccount(plan.To, plan.Mint, plan.DestinationTokenAccount)
	if err != nil {
		return nil, err
	}

	var instructions []solana.Instruction
	if plan.CreateDestinationAccount {
		// Idempotent, so an account that appeared between the node check and
		// inclusion is a no-op rather than a failed transaction. A plain create
		// would fail the whole transfer on a race this system does not control,
		// and on Solana a failed transaction still costs the window.
		instructions = append(instructions,
			associatedtokenaccount.NewCreateIdempotentInstruction(
				s.key.PublicKey(), to, mint).Build())
	}
	// Checked, so the CLUSTER refuses a transfer whose decimals disagree with
	// the mint. The scale comes from the allowlist and the amount was computed
	// with it; this is the chain checking that arithmetic against the mint
	// itself, and a mismatch aborts instead of moving the wrong amount.
	instructions = append(instructions, token.NewTransferCheckedInstruction(
		plan.Amount, plan.Decimals, source, mint, destination,
		s.key.PublicKey(), nil).Build())
	return instructions, nil
}

// tokenAccount re-derives one associated token account and refuses the plan if
// the caller's value differs.
func (s *KeySigner) tokenAccount(owner, mint, claimed string) (solana.PublicKey, error) {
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

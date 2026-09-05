package xrploutbound

import (
	"errors"
	"fmt"
	"strings"

	xrpl_wallet "github.com/Peersyst/xrpl-go/xrpl/wallet"
)

// KeySigner signs with the project's XRPL account key held in process memory.
// It wraps the SDK wallet directly because BaseXRPLWallet discards the hash the
// SDK returns alongside the blob, and the intent row and settlement key on it.
type KeySigner struct {
	wallet  *xrpl_wallet.Wallet
	address string
}

var ErrInvalidSigner = errors.New("invalid XRPL signer")

// NewKeySigner takes the already-derived SDK wallet (BaseXRPLWallet.SDKWallet)
// so the derivation path has one copy.
func NewKeySigner(wallet *xrpl_wallet.Wallet) (*KeySigner, error) {
	if wallet == nil || wallet.PrivateKey == "" {
		return nil, ErrInvalidSigner
	}
	address := strings.TrimSpace(string(wallet.ClassicAddress))
	// An empty address would send from nowhere and be rejected with no clue why.
	if address == "" {
		return nil, fmt.Errorf("%w: the wallet has no classic address", ErrInvalidSigner)
	}
	return &KeySigner{wallet: wallet, address: address}, nil
}

// Address is the classic r-address. Case significant: base58check, not hex.
func (s *KeySigner) Address() string {
	if s == nil {
		return ""
	}
	return s.address
}

// Sign returns the blob and the transaction hash the SDK computed for it.
func (s *KeySigner) Sign(payment map[string]any) (string, string, error) {
	if s == nil || s.wallet == nil {
		return "", "", ErrInvalidSigner
	}
	if payment == nil {
		return "", "", fmt.Errorf("%w: no payment to sign", ErrInvalidSigner)
	}
	// The SDK signs whatever map it is handed, even a Payment with no Account. A
	// blob signed by a key the ledger does not believe owns the account is
	// rejected as tefBAD_AUTH after this lane has recorded it as sent.
	account, _ := payment["Account"].(string)
	if account != s.address {
		return "", "", fmt.Errorf(
			"%w: the payment is from %q but this signer holds %q",
			ErrInvalidSigner, account, s.address)
	}
	blob, hash, err := s.wallet.Sign(payment)
	if err != nil {
		return "", "", fmt.Errorf("sign the XRPL payment: %w", err)
	}
	if strings.TrimSpace(blob) == "" || strings.TrimSpace(hash) == "" {
		return "", "", fmt.Errorf("%w: signing produced no blob or no hash", ErrInvalidSigner)
	}
	return blob, hash, nil
}

var _ Signer = (*KeySigner)(nil)

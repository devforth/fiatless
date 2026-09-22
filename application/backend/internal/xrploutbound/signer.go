package xrploutbound

import (
	"errors"
	"fmt"
	"strings"

	xrpl_wallet "github.com/Peersyst/xrpl-go/xrpl/wallet"
)

// Wraps the SDK wallet directly: BaseXRPLWallet discards the hash the intent and settlement key on.
type KeySigner struct {
	wallet  *xrpl_wallet.Wallet
	address string
}

var ErrInvalidSigner = errors.New("invalid XRPL signer")

func NewKeySigner(wallet *xrpl_wallet.Wallet) (*KeySigner, error) {
	if wallet == nil || wallet.PrivateKey == "" {
		return nil, ErrInvalidSigner
	}
	address := strings.TrimSpace(string(wallet.ClassicAddress))
	if address == "" {
		return nil, fmt.Errorf("%w: the wallet has no classic address", ErrInvalidSigner)
	}
	return &KeySigner{wallet: wallet, address: address}, nil
}

// Classic r-address; case significant.
func (s *KeySigner) Address() string {
	if s == nil {
		return ""
	}
	return s.address
}

func (s *KeySigner) Sign(payment map[string]any) (string, string, error) {
	if s == nil || s.wallet == nil {
		return "", "", ErrInvalidSigner
	}
	if payment == nil {
		return "", "", fmt.Errorf("%w: no payment to sign", ErrInvalidSigner)
	}
	// The SDK signs any map; a foreign Account fails as tefBAD_AUTH only after the send is recorded.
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

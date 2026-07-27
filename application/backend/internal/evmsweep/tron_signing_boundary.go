package evmsweep

import (
	"context"

	"fiatless/internal/tronoutbound"
)

// ResolvedTronSourceSigner is the Tron sibling of ResolvedSourceSigner.
//
// # Why a sibling and not a widened ResolvedSourceSigner
//
// ResolvedSourceSigner wraps a withdrawal.TransactionSigner, whose two methods
// are `GetAddress() *address.EthereumAddress` and
// `SignTransaction(*types.Transaction, *big.Int)`. Neither has a Tron meaning:
// there is no *types.Transaction to sign and no chain id to sign it against. A
// Tron signer cannot satisfy that interface, and making it satisfy one by
// returning zero values would produce a signer that silently signs nothing.
//
// So the two live side by side, sharing the parts that ARE the same: the key
// reference and version validators, and the rule that the signer is opaque
// outside this package. That mirrors how the rest of the Tron lane is split —
// separate node adapter, separate planner, separate signing persistence — and
// keeps each type honest about what it can do.
type ResolvedTronSourceSigner struct {
	signer       tronoutbound.Signer
	keyReference string
	keyVersion   string
}

// NewResolvedTronSourceSigner validates a signer and its secret-free key
// evidence.
//
// The address check is the important one. tronoutbound's builder derives the
// transaction's `from` from signer.Address(), so a signer whose address is blank
// or malformed would produce a transaction spending from nowhere — and Address()
// has no error channel, which is exactly why it has to be checked here, at
// construction, rather than at signing time.
func NewResolvedTronSourceSigner(
	signer tronoutbound.Signer,
	keyReference string,
	keyVersion string,
) (ResolvedTronSourceSigner, error) {
	if nilInterface(signer) || !validSignerKeyReference(keyReference) ||
		!validSignerKeyVersion(keyVersion) {
		return ResolvedTronSourceSigner{}, ErrSourceSignerMismatch
	}
	if !TronProfile.canonicalStoredAddress(signer.Address()) {
		return ResolvedTronSourceSigner{}, ErrSourceSignerMismatch
	}
	return ResolvedTronSourceSigner{
		signer: signer, keyReference: keyReference, keyVersion: keyVersion,
	}, nil
}

// Address is the address this signer will sign from, which is what the builder
// puts in the transaction body.
func (s ResolvedTronSourceSigner) Address() string {
	if nilInterface(s.signer) {
		return ""
	}
	return s.signer.Address()
}

func (s ResolvedTronSourceSigner) SignerKeyReference() string { return s.keyReference }

func (s ResolvedTronSourceSigner) SignerKeyVersion() string { return s.keyVersion }

// signerFor exposes the wrapped signer to this package only, so the orchestrator
// can hand it to tronoutbound.BuildSignedTransaction without the signer becoming
// reachable from anywhere else.
func (s ResolvedTronSourceSigner) signerFor() tronoutbound.Signer { return s.signer }

// TronSourceSignerResolver mirrors SourceSignerResolver.
//
// It takes the same SourceSignerIdentity, deliberately: that struct is compared
// WHOLE between resolve time and sign time to detect a re-pointed wallet, so a
// second identity type would be a second thing to keep comparable. On Tron
// EIP155ChainID is zero and CoinType is 195; both sides agree because both read
// the same row.
type TronSourceSignerResolver interface {
	ResolveTronSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedTronSourceSigner, error)
}

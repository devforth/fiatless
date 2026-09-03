package evmsweep

import (
	"context"

	"fiatless/internal/tronoutbound"
)

// ResolvedTronSourceSigner is the Tron sibling of ResolvedSourceSigner: see
// resolvedSigner for why the non-EVM signers share one shape and why that
// shape is not the EVM one.
type ResolvedTronSourceSigner = resolvedSigner[tronoutbound.Signer]

// NewResolvedTronSourceSigner validates a signer and its secret-free key
// evidence. tronoutbound's builder derives the transaction's `from` from
// signer.Address(), so a blank or malformed address would produce a
// transaction spending from nowhere; it is refused here, at construction.
func NewResolvedTronSourceSigner(
	signer tronoutbound.Signer,
	keyReference string,
	keyVersion string,
) (ResolvedTronSourceSigner, error) {
	return newResolvedSigner(TronProfile, signer, keyReference, keyVersion)
}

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

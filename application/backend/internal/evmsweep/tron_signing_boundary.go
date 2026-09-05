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
// evidence; the builder derives the transaction's `from` from signer.Address(),
// so a malformed address is refused at construction.
func NewResolvedTronSourceSigner(
	signer tronoutbound.Signer,
	keyReference string,
	keyVersion string,
) (ResolvedTronSourceSigner, error) {
	return newResolvedSigner(TronProfile, signer, keyReference, keyVersion)
}

// TronSourceSignerResolver mirrors SourceSignerResolver and takes the same
// SourceSignerIdentity, which is compared whole between resolve and sign time;
// on Tron EIP155ChainID is zero and CoinType is 195.
type TronSourceSignerResolver interface {
	ResolveTronSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedTronSourceSigner, error)
}

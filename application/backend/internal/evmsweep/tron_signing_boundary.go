package evmsweep

import (
	"context"

	"fiatless/internal/tronoutbound"
)

type ResolvedTronSourceSigner = resolvedSigner[tronoutbound.Signer]

func NewResolvedTronSourceSigner(
	signer tronoutbound.Signer,
	keyReference string,
	keyVersion string,
) (ResolvedTronSourceSigner, error) {
	return newResolvedSigner(TronProfile, signer, keyReference, keyVersion)
}

type TronSourceSignerResolver interface {
	ResolveTronSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedTronSourceSigner, error)
}

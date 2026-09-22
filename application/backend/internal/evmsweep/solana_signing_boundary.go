package evmsweep

import (
	"context"

	"fiatless/internal/solanaoutbound"
)

type ResolvedSolanaSourceSigner = resolvedSigner[solanaoutbound.SweepSigner]

func NewResolvedSolanaSourceSigner(
	signer solanaoutbound.SweepSigner,
	keyReference string,
	keyVersion string,
) (ResolvedSolanaSourceSigner, error) {
	return newResolvedSigner(SolanaProfile, signer, keyReference, keyVersion)
}

// Called for the treasury (fee payer) and the deposit wallet (authority), told apart by Role.
type SolanaSourceSignerResolver interface {
	ResolveSolanaSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedSolanaSourceSigner, error)
}

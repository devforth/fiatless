package evmsweep

import (
	"context"

	"fiatless/internal/solanaoutbound"
)

// ResolvedSolanaSourceSigner is the Solana sibling of ResolvedSourceSigner: see
// resolvedSigner for why the non-EVM signers share one shape and why that
// shape is not the EVM one (a Solana account is a 32-byte key).
type ResolvedSolanaSourceSigner = resolvedSigner[solanaoutbound.SweepSigner]

// NewResolvedSolanaSourceSigner validates a signer and its secret-free key
// evidence; the address is checked at construction because SweepSigner.Address()
// has no error channel.
func NewResolvedSolanaSourceSigner(
	signer solanaoutbound.SweepSigner,
	keyReference string,
	keyVersion string,
) (ResolvedSolanaSourceSigner, error) {
	return newResolvedSigner(SolanaProfile, signer, keyReference, keyVersion)
}

// SolanaSourceSignerResolver resolves one exact frozen custody identity. It is
// called twice per consolidation, for the treasury (fee payer) and the deposit
// wallet (authority), distinguished by SourceSignerIdentity.Role; one interface
// because the identity struct is compared whole between resolve and sign time.
type SolanaSourceSignerResolver interface {
	ResolveSolanaSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedSolanaSourceSigner, error)
}

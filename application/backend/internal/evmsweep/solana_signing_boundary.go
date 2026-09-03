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

// SolanaSourceSignerResolver resolves one exact frozen custody identity.
//
// # It is called TWICE per consolidation, and that is the shape of this chain
//
// A Solana consolidation carries two signatures: the TREASURY as fee payer and
// the DEPOSIT WALLET as authority. Neither key can build the transaction alone,
// so both are resolved — through this one interface, with two different
// SourceSignerIdentity values whose Role field is what distinguishes them.
//
// One interface rather than two because the identity struct already carries the
// role, and it is compared WHOLE between resolve time and sign time to detect a
// re-pointed wallet. A second resolver type would be a second thing to keep
// comparable, and the two would eventually disagree about which key a role
// means.
type SolanaSourceSignerResolver interface {
	ResolveSolanaSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedSolanaSourceSigner, error)
}

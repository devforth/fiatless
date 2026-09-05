package evmsweep

import (
	"context"

	"fiatless/internal/xrploutbound"
)

// ResolvedXRPLSourceSigner wraps xrploutbound.Signer, the interface the
// withdrawal lane signs through; see resolvedSigner for the shared shape.
type ResolvedXRPLSourceSigner = resolvedSigner[xrploutbound.Signer]

// NewResolvedXRPLSourceSigner validates a signer and its secret-free key
// evidence; the address is checked here because Address() has no error channel.
func NewResolvedXRPLSourceSigner(
	signer xrploutbound.Signer,
	keyReference string,
	keyVersion string,
) (ResolvedXRPLSourceSigner, error) {
	return newResolvedSigner(XRPLProfile, signer, keyReference, keyVersion)
}

// XRPLSourceSignerResolver resolves one exact frozen custody identity, once
// per consolidation: the treasury contributes no signature.
type XRPLSourceSignerResolver interface {
	ResolveXRPLSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedXRPLSourceSigner, error)
}

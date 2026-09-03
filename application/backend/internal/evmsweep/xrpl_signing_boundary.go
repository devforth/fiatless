package evmsweep

import (
	"context"

	"fiatless/internal/xrploutbound"
)

// ResolvedXRPLSourceSigner is the XRPL sibling of ResolvedSourceSigner: see
// resolvedSigner for why the non-EVM signers share one shape and why that
// shape is not the EVM one (an AccountID would mis-render through
// *common.Address). The wrapped signer is xrploutbound.Signer, the interface
// the WITHDRAWAL lane already signs through, so there is one place for the
// "the payment's Account must be this signer's address" check to live.
type ResolvedXRPLSourceSigner = resolvedSigner[xrploutbound.Signer]

// NewResolvedXRPLSourceSigner validates a signer and its secret-free key
// evidence; the address is checked at construction because Signer.Address()
// has no error channel.
func NewResolvedXRPLSourceSigner(
	signer xrploutbound.Signer,
	keyReference string,
	keyVersion string,
) (ResolvedXRPLSourceSigner, error) {
	return newResolvedSigner(XRPLProfile, signer, keyReference, keyVersion)
}

// XRPLSourceSignerResolver resolves one exact frozen custody identity.
//
// It is called ONCE per consolidation, unlike Solana's. An XRPL Payment names
// one account, which signs and pays; the treasury is only the destination and
// contributes no signature, so there is no second key to resolve and no second
// role to distinguish.
type XRPLSourceSignerResolver interface {
	ResolveXRPLSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedXRPLSourceSigner, error)
}

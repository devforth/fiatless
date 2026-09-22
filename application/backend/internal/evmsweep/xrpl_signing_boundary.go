package evmsweep

import (
	"context"

	"fiatless/internal/xrploutbound"
)

type ResolvedXRPLSourceSigner = resolvedSigner[xrploutbound.Signer]

func NewResolvedXRPLSourceSigner(
	signer xrploutbound.Signer,
	keyReference string,
	keyVersion string,
) (ResolvedXRPLSourceSigner, error) {
	return newResolvedSigner(XRPLProfile, signer, keyReference, keyVersion)
}

type XRPLSourceSignerResolver interface {
	ResolveXRPLSourceSigner(
		context.Context, SourceSignerIdentity,
	) (ResolvedXRPLSourceSigner, error)
}

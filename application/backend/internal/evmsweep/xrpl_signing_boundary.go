package evmsweep

import (
	"context"

	"fiatless/internal/xrploutbound"
)

// ResolvedXRPLSourceSigner is the XRPL sibling of ResolvedSourceSigner,
// ResolvedTronSourceSigner and ResolvedSolanaSourceSigner.
//
// # Why a fourth sibling and not a widened ResolvedSourceSigner
//
// ResolvedSourceSigner wraps a withdrawal.TransactionSigner, whose address
// accessor returns *common.Address -- go-ethereum's TWENTY-BYTE type. An XRPL
// AccountID is twenty bytes too, and that near-miss is exactly why it must not
// be reused: the bytes would fit and the RENDERING would not, so an address
// round-tripped through common.Address comes back as 0x-hex and every base58check
// comparison downstream fails, or worse, a value that happens to render as a
// valid-looking address is signed for.
//
// What the four DO share is the parts that are the same: the key reference and
// version validators, the whole-struct SourceSignerIdentity that is compared
// between resolve time and sign time, and the rule that the signer stays opaque
// outside this package.
//
// The wrapped signer is xrploutbound.Signer, the interface the WITHDRAWAL lane
// already signs through. That reuse is deliberate: it is the type that keeps the
// SDK wallet and the key itself out of the durable layer, and a second signing
// interface for the same chain would be a second place for the "the payment's
// Account must be this signer's address" check to be missing.
type ResolvedXRPLSourceSigner struct {
	signer       xrploutbound.Signer
	keyReference string
	keyVersion   string
}

// NewResolvedXRPLSourceSigner validates a signer and its secret-free key
// evidence.
//
// The address check is the important one, and it is done HERE at construction
// rather than at signing: xrploutbound.Signer.Address() has no error channel, so
// a key that derived nothing usable would otherwise reach the builder, which
// compares it against the plan and fails with a mismatch that names two
// addresses instead of the missing key.
func NewResolvedXRPLSourceSigner(
	signer xrploutbound.Signer,
	keyReference string,
	keyVersion string,
) (ResolvedXRPLSourceSigner, error) {
	if nilInterface(signer) || !validSignerKeyReference(keyReference) ||
		!validSignerKeyVersion(keyVersion) {
		return ResolvedXRPLSourceSigner{}, ErrSourceSignerMismatch
	}
	if !XRPLProfile.canonicalStoredAddress(signer.Address()) {
		return ResolvedXRPLSourceSigner{}, ErrSourceSignerMismatch
	}
	return ResolvedXRPLSourceSigner{
		signer: signer, keyReference: keyReference, keyVersion: keyVersion,
	}, nil
}

// Address is the classic r-address this key signs as. Case significant.
func (s ResolvedXRPLSourceSigner) Address() string {
	if nilInterface(s.signer) {
		return ""
	}
	return s.signer.Address()
}

func (s ResolvedXRPLSourceSigner) SignerKeyReference() string { return s.keyReference }

func (s ResolvedXRPLSourceSigner) SignerKeyVersion() string { return s.keyVersion }

// signerFor exposes the wrapped signer to this package only, so the signer does
// not become reachable from anywhere else.
func (s ResolvedXRPLSourceSigner) signerFor() xrploutbound.Signer { return s.signer }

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

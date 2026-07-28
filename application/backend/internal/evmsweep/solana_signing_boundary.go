package evmsweep

import (
	"context"

	"fiatless/internal/solanaoutbound"
)

// ResolvedSolanaSourceSigner is the Solana sibling of ResolvedSourceSigner and
// ResolvedTronSourceSigner.
//
// # Why a third sibling and not a widened ResolvedSourceSigner
//
// ResolvedSourceSigner wraps a withdrawal.TransactionSigner, whose address
// accessor returns *common.Address — go-ethereum's TWENTY-BYTE type. A Solana
// account is a 32-byte ed25519 public key; there is no lossless way to put one
// in that type, and a signer that returned a truncated or zero address would
// pass construction and then sign for an account nobody holds. That typing is
// what the v1 audit records as the reason this lane could not simply reuse the
// EVM boundary.
//
// What the three DO share is the parts that are the same: the key reference and
// version validators, the whole-struct SourceSignerIdentity that is compared
// between resolve time and sign time, and the rule that the signer stays opaque
// outside this package.
type ResolvedSolanaSourceSigner struct {
	signer       solanaoutbound.SweepSigner
	keyReference string
	keyVersion   string
}

// NewResolvedSolanaSourceSigner validates a signer and its secret-free key
// evidence.
//
// The address check is the important one, and it is done HERE at construction
// rather than at signing: SweepSigner.Address() has no error channel, so a key
// that derived nothing usable would otherwise reach the builder, which compares
// it against the plan and fails with a mismatch that names two addresses instead
// of the missing key.
func NewResolvedSolanaSourceSigner(
	signer solanaoutbound.SweepSigner,
	keyReference string,
	keyVersion string,
) (ResolvedSolanaSourceSigner, error) {
	if nilInterface(signer) || !validSignerKeyReference(keyReference) ||
		!validSignerKeyVersion(keyVersion) {
		return ResolvedSolanaSourceSigner{}, ErrSourceSignerMismatch
	}
	if !SolanaProfile.canonicalStoredAddress(signer.Address()) {
		return ResolvedSolanaSourceSigner{}, ErrSourceSignerMismatch
	}
	return ResolvedSolanaSourceSigner{
		signer: signer, keyReference: keyReference, keyVersion: keyVersion,
	}, nil
}

// Address is the base58 pubkey this key signs as. Case significant.
func (s ResolvedSolanaSourceSigner) Address() string {
	if nilInterface(s.signer) {
		return ""
	}
	return s.signer.Address()
}

func (s ResolvedSolanaSourceSigner) SignerKeyReference() string { return s.keyReference }

func (s ResolvedSolanaSourceSigner) SignerKeyVersion() string { return s.keyVersion }

// signerFor exposes the wrapped signer to this package only, so the orchestrator
// can hand it to solanaoutbound.BuildSignedSweep without the signer becoming
// reachable from anywhere else.
func (s ResolvedSolanaSourceSigner) signerFor() solanaoutbound.SweepSigner {
	return s.signer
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

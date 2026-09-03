package evmsweep

// chainSigner is what every non-EVM signer exposes to this package: the
// address it signs from. tronoutbound.Signer, solanaoutbound.SweepSigner and
// xrploutbound.Signer all satisfy it.
type chainSigner interface{ Address() string }

// resolvedSigner is the one shape behind ResolvedTronSourceSigner,
// ResolvedSolanaSourceSigner and ResolvedXRPLSourceSigner: a chain's signer
// plus the secret-free key evidence that names it.
//
// # Why it is not ResolvedSourceSigner
//
// ResolvedSourceSigner wraps a withdrawal.TransactionSigner, whose address is
// go-ethereum's TWENTY-BYTE *common.Address and whose signing method takes a
// *types.Transaction and a chain id. None of that has a meaning on these
// chains: a Solana account is a 32-byte ed25519 key that cannot fit, an XRPL
// AccountID is twenty bytes that would silently MIS-RENDER as 0x-hex through
// it, and a Tron signer has no *types.Transaction to sign. What the four DO
// share is here: the key reference and version validators, the address check
// at construction, and the rule that the signer stays opaque outside this
// package -- signerFor hands it to the builder and nothing else.
type resolvedSigner[S chainSigner] struct {
	signer       S
	keyReference string
	keyVersion   string
}

// newResolvedSigner validates a signer and its secret-free key evidence.
//
// The address check is done HERE, at construction, rather than at signing:
// Address() has no error channel, so a key that derived nothing usable would
// otherwise reach the builder and fail with a mismatch that names two
// addresses instead of the missing key.
func newResolvedSigner[S chainSigner](
	profile ProtocolProfile, signer S, keyReference, keyVersion string,
) (resolvedSigner[S], error) {
	if nilInterface(signer) || !validSignerKeyReference(keyReference) ||
		!validSignerKeyVersion(keyVersion) ||
		!profile.canonicalStoredAddress(signer.Address()) {
		return resolvedSigner[S]{}, ErrSourceSignerMismatch
	}
	return resolvedSigner[S]{
		signer: signer, keyReference: keyReference, keyVersion: keyVersion,
	}, nil
}

// Address is the address this signer will sign from, in the chain's canonical
// stored form. Case significant off EVM.
func (s resolvedSigner[S]) Address() string {
	if nilInterface(s.signer) {
		return ""
	}
	return s.signer.Address()
}

func (s resolvedSigner[S]) SignerKeyReference() string { return s.keyReference }

func (s resolvedSigner[S]) SignerKeyVersion() string { return s.keyVersion }

// signerFor exposes the wrapped signer to this package only.
func (s resolvedSigner[S]) signerFor() S { return s.signer }

// The wrapped signer holds key material, so the wrapper must never print it.
// ResolvedSourceSigner has the same three methods in signing_redaction.go;
// before this type existed the three chain siblings had none.

func (resolvedSigner[S]) String() string { return "ResolvedSourceSigner{redacted}" }

func (resolvedSigner[S]) GoString() string { return "ResolvedSourceSigner{redacted}" }

func (resolvedSigner[S]) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"ResolvedSourceSigner","redacted":true}`), nil
}

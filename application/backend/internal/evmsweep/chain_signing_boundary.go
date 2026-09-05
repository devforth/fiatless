package evmsweep

// chainSigner is what every non-EVM signer exposes to this package: the
// address it signs from. tronoutbound.Signer, solanaoutbound.SweepSigner and
// xrploutbound.Signer all satisfy it.
type chainSigner interface{ Address() string }

// resolvedSigner is the one shape behind the Tron, Solana and XRPL resolved
// signers: a chain's signer plus the secret-free key evidence that names it.
// It is not ResolvedSourceSigner because that wraps a
// withdrawal.TransactionSigner whose 20-byte common.Address and
// *types.Transaction have no meaning on these chains. The signer stays opaque
// outside this package; signerFor hands it to the builder and nothing else.
type resolvedSigner[S chainSigner] struct {
	signer       S
	keyReference string
	keyVersion   string
}

// newResolvedSigner validates a signer and its key evidence. The address is
// checked at construction because Address() has no error channel.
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

func (resolvedSigner[S]) String() string { return "ResolvedSourceSigner{redacted}" }

func (resolvedSigner[S]) GoString() string { return "ResolvedSourceSigner{redacted}" }

func (resolvedSigner[S]) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"ResolvedSourceSigner","redacted":true}`), nil
}

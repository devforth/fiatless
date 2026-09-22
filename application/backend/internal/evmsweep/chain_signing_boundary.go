package evmsweep

type chainSigner interface{ Address() string }

type resolvedSigner[S chainSigner] struct {
	signer       S
	keyReference string
	keyVersion   string
}

// The address is checked here because Address() has no error channel.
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

func (s resolvedSigner[S]) Address() string {
	if nilInterface(s.signer) {
		return ""
	}
	return s.signer.Address()
}

func (s resolvedSigner[S]) SignerKeyReference() string { return s.keyReference }

func (s resolvedSigner[S]) SignerKeyVersion() string { return s.keyVersion }

func (s resolvedSigner[S]) signerFor() S { return s.signer }

// The wrapped signer holds key material, so the wrapper must never print it.

func (resolvedSigner[S]) String() string { return "ResolvedSourceSigner{redacted}" }

func (resolvedSigner[S]) GoString() string { return "ResolvedSourceSigner{redacted}" }

func (resolvedSigner[S]) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"ResolvedSourceSigner","redacted":true}`), nil
}

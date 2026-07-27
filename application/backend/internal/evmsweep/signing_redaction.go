package evmsweep

func (ResolvedSourceSigner) String() string {
	return "ResolvedSourceSigner{redacted}"
}

func (ResolvedSourceSigner) GoString() string {
	return "ResolvedSourceSigner{redacted}"
}

func (ResolvedSourceSigner) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"ResolvedSourceSigner","redacted":true}`), nil
}

func (SignedPersistedTransfer) String() string {
	return "SignedPersistedTransfer{redacted}"
}

func (SignedPersistedTransfer) GoString() string {
	return "SignedPersistedTransfer{redacted}"
}

func (SignedPersistedTransfer) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"SignedPersistedTransfer","redacted":true}`), nil
}

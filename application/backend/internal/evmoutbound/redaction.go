package evmoutbound

// String, GoString and MarshalJSON redact these values: fmt and encoding/json
// reflection would otherwise print the signed transaction bytes.
func (SignedTransaction) String() string {
	return "SignedTransaction{redacted}"
}

func (SignedTransaction) GoString() string {
	return "SignedTransaction{redacted}"
}

func (SignedTransaction) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"SignedTransaction","redacted":true}`), nil
}

func (PersistedSignedTransactionEvidence) String() string {
	return "PersistedSignedTransactionEvidence{redacted}"
}

func (PersistedSignedTransactionEvidence) GoString() string {
	return "PersistedSignedTransactionEvidence{redacted}"
}

func (PersistedSignedTransactionEvidence) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"PersistedSignedTransactionEvidence","redacted":true}`), nil
}

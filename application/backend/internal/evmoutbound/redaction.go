package evmoutbound

// Redacted: fmt and encoding/json reflection would otherwise print the signed bytes.
func (SignedTransaction) String() string {
	return "SignedTransaction{redacted}"
}

func (SignedTransaction) GoString() string {
	return "SignedTransaction{redacted}"
}

func (SignedTransaction) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"SignedTransaction","redacted":true}`), nil
}

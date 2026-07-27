package etherscan

import "fmt"

// TransportError preserves errors.Is/errors.As classification through Unwrap
// while deliberately omitting the underlying message from Error(). net/http
// transport errors commonly echo the full request URL, which contains the
// Etherscan API key query parameter.
type TransportError struct {
	action string
	phase  string
	cause  error
}

func (e *TransportError) Error() string {
	if e == nil {
		return "etherscan transport request failed"
	}
	return fmt.Sprintf("etherscan %s: %s failed", e.action, e.phase)
}

func (e *TransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func redactedTransportError(action, phase string, cause error) error {
	return &TransportError{action: action, phase: phase, cause: cause}
}

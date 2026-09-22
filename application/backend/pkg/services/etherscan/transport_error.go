package etherscan

import "fmt"

// Error() omits the cause: net/http transport errors echo the full URL, which carries the API key.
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

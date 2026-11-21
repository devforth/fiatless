package httpclient

import (
	"net/http"
	"net/url"
	"regexp"
)

// Do is how every node, index and explorer client sends: a redirect is refused, never followed, since a provider's
// could aim the call at an internal service or move it to plain http; and the error shows the endpoint as scheme and
// host only, since net/http quotes the whole URL and a provider's key rides in its path, query or user info.
func Do(client *http.Client, request *http.Request) (*http.Response, error) {
	guarded := *client
	guarded.CheckRedirect = RefuseRedirect
	response, err := guarded.Do(request)
	return response, Redact(err)
}

// A URL as net/http (quoted) and the node libraries print one in an error. Greedy to the next space or quote: a key
// may hold a parenthesis, and a closing one swallowed is only cosmetic.
var endpointPattern = regexp.MustCompile(`https?://[^\s"]+`)

// RedactURLs cuts every URL in text to its scheme and host.
func RedactURLs(text string) string {
	return endpointPattern.ReplaceAllStringFunc(text, func(raw string) string {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" {
			return "<endpoint>"
		}
		return parsed.Scheme + "://" + parsed.Host
	})
}

// Redact keeps err's chain and shows its text with every URL cut to scheme and host.
func Redact(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	redacted := RedactURLs(text)
	if redacted == text {
		return err
	}
	return &redactedError{cause: err, text: redacted}
}

type redactedError struct {
	cause error
	text  string
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.cause }

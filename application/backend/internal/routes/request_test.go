package routes

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
)

type memberProbe struct {
	Enabled *bool             `json:"enabled"`
	Reason  string            `json:"reason"`
	Inner   *memberProbeInner `json:"inner"`
	Items   []memberProbeItem `json:"items"`
	Sources map[string]string `json:"sources"`
	Skipped string            `json:"-"`
}

type memberProbeInner struct {
	Count int `json:"count"`
}

type memberProbeItem struct {
	Code string `json:"code"`
}

func decodeBody(t *testing.T, body string) (*memberProbe, error) {
	t.Helper()
	return decodeAs(t, "application/json", body)
}

func decodeAs(t *testing.T, contentType, body string) (*memberProbe, error) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	var payload *memberProbe
	err := DecodeJSON(request, &payload)
	return payload, err
}

// As the merchant API's bodies: a body sent as anything but JSON is a 415, and anything after the value a 400.
func TestABodyIsJSONAloneWithNothingAfterIt(t *testing.T) {
	for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded", "application/json-seq", "json"} {
		var refused *apperr.Error
		if _, err := decodeAs(t, contentType, `{"reason":"r"}`); !errors.As(err, &refused) ||
			refused.Kind != apperr.UnsupportedMediaType {
			t.Errorf("Content-Type %q = %v, want the 415", contentType, err)
		}
	}
	for _, trailing := range []string{` {"reason":"s"}`, ` garbage`, `]`, ` null`} {
		var refused *apperr.Error
		if _, err := decodeBody(t, `{"reason":"r"}`+trailing); !errors.As(err, &refused) || refused.Kind != apperr.Invalid {
			t.Errorf("a body with %q after its value = %v, want the 400", trailing, err)
		}
	}
	for _, contentType := range []string{"application/json", "application/json; charset=utf-8", "Application/JSON"} {
		if payload, err := decodeAs(t, contentType, "{\"reason\":\"r\"}\n\t "); err != nil || payload == nil ||
			payload.Reason != "r" {
			t.Errorf("Content-Type %q with trailing space = %+v, %v; want it decoded", contentType, payload, err)
		}
	}
}

// encoding/json matches a member to a field by case when no name is exact, and the last of two wins: the console audits
// one member and the backend would apply another.
func TestABodyNamingAFieldTwiceOrInAnotherCaseIsRefused(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"a case variant after the field":   {`{"enabled":false,"Enabled":true,"reason":"r"}`, `"Enabled" differs from "enabled" only by case`},
		"a case variant alone":             {`{"ENABLED":true,"reason":"r"}`, `"ENABLED" differs from "enabled" only by case`},
		"a long s that folds to s":         {`{"enabled":true,"reason":"r","\u017fources":{"kraken":"A"}}`, `only by case`},
		"a member twice":                   {`{"enabled":false,"reason":"r","enabled":true}`, `"enabled" appears twice`},
		"a member twice in a nested field": {`{"enabled":true,"reason":"r","inner":{"count":1,"count":2}}`, `"count" appears twice`},
		"a member twice in an array item":  {`{"enabled":true,"reason":"r","items":[{"code":"a"},{"code":"b","code":"c"}]}`, `"code" appears twice`},
		"a map key twice":                  {`{"enabled":true,"reason":"r","sources":{"kraken":"A","kraken":"B"}}`, `"kraken" appears twice`},
		"an unknown field":                 {`{"enabled":true,"reason":"r","callback":"x"}`, `unknown field "callback"`},
		"a skipped field":                  {`{"enabled":true,"reason":"r","Skipped":"x"}`, `unknown field "Skipped"`},
	} {
		if payload, err := decodeBody(t, c.body); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %s decoded as %+v, %v; want a refusal naming %s", name, c.body, payload, err, c.want)
		}
	}

	payload, err := decodeBody(t,
		`{"enabled":false,"reason":"r","inner":{"count":2},"items":[{"code":"a"},{"code":"b"}],"sources":{"kraken":"A","Kraken":"B"}}`)
	if err != nil || payload == nil || *payload.Enabled || payload.Inner.Count != 2 || len(payload.Items) != 2 ||
		len(payload.Sources) != 2 {
		t.Fatalf("an exact body = %+v, %v; want it decoded, map keys of either case kept", payload, err)
	}
	if payload, err := decodeBody(t, `null`); err != nil || payload != nil {
		t.Fatalf("null = %+v, %v; want a nil payload", payload, err)
	}
}

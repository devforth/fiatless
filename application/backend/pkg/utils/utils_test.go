package utils

import (
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Keccak-256 (Ethereum's pre-standard padding), not FIPS-202 SHA3-256, which would give 0xd2a6d...
func TestGetFunctionSelectorIsKeccak256(t *testing.T) {
	if got := hex.EncodeToString(GetFunctionSelector("transfer(address,uint256)")); got != "a9059cbb" {
		t.Fatalf("selector = %s, want a9059cbb", got)
	}
}

type utcProbeInner struct {
	At    *time.Time `json:"at"`
	Never *time.Time `json:"never"`
}

// encoding/json writes an embedded unexported struct's exported fields as the outer struct's own.
type utcProbePromoted struct {
	Promoted time.Time `json:"promoted"`
}

type utcProbe struct {
	utcProbePromoted
	Created time.Time                `json:"created"`
	Inner   utcProbeInner            `json:"inner"`
	List    []utcProbeInner          `json:"list"`
	ByName  map[string]time.Time     `json:"by_name"`
	Any     any                      `json:"any"`
	Raw     json.RawMessage          `json:"raw"`
	Nested  []map[string]*time.Time  `json:"nested"`
	Hidden  time.Time                `json:"-"`
	Arrays  [1]utcProbeInner         `json:"arrays"`
	Plain   map[string]string        `json:"plain"`
	Embed   struct{ When time.Time } `json:"embed"`
}

// The driver scans timestamptz in the host's zone: an API answer must spell every instant in UTC, whatever the host.
func TestRespondWithJSONWritesEveryTimeInUTC(t *testing.T) {
	kyiv := time.FixedZone("EET", 2*60*60)
	at := time.Date(2026, 11, 23, 14, 11, 36, 126943000, kyiv)
	payload := utcProbe{
		utcProbePromoted: utcProbePromoted{Promoted: at},
		Created:          at, Inner: utcProbeInner{At: &at}, List: []utcProbeInner{{At: &at}},
		ByName: map[string]time.Time{"x": at}, Any: map[string]any{"deep": []any{at}},
		Raw: json.RawMessage(`{"kept":"2026-11-23T14:11:36+02:00"}`), Nested: []map[string]*time.Time{{"y": &at}},
		Hidden: at, Arrays: [1]utcProbeInner{{At: &at}}, Plain: map[string]string{"text": "+02:00"},
		Embed: struct{ When time.Time }{When: at},
	}
	recorder := httptest.NewRecorder()
	if err := RespondWithJSON(recorder, 200, payload); err != nil {
		t.Fatal(err)
	}
	body := recorder.Body.String()
	const utc = `"2026-11-23T12:11:36.126943Z"`
	if count := strings.Count(body, utc); count != 9 {
		t.Fatalf("%d times in UTC, want 9: %s", count, body)
	}
	// Text that only looks like a time is the caller's data: raw JSON and strings pass through.
	if !strings.Contains(body, `"kept":"2026-11-23T14:11:36+02:00"`) || !strings.Contains(body, `"text":"+02:00"`) {
		t.Fatalf("a string or raw member was rewritten: %s", body)
	}
	if strings.Count(body, "+02:00") != 2 {
		t.Fatalf("a time kept its zone: %s", body)
	}
	// The payload is the caller's: nothing it holds moves zone.
	if payload.Created.Location() != kyiv || payload.Inner.At.Location() != kyiv || payload.List[0].At.Location() != kyiv ||
		payload.ByName["x"].Location() != kyiv || (*payload.Nested[0]["y"]).Location() != kyiv ||
		payload.Promoted.Location() != kyiv {
		t.Fatalf("the payload was changed: %+v", payload)
	}
	// A struct whose only time is promoted from an embedded unexported struct still holds a time.
	promoted := httptest.NewRecorder()
	if err := RespondWithJSON(promoted, 200, struct{ utcProbePromoted }{utcProbePromoted{Promoted: at}}); err != nil ||
		promoted.Body.String() != `{"promoted":`+utc+`}` {
		t.Fatalf("a promoted time = %s, %v; want it in UTC", promoted.Body.String(), err)
	}
	if err := RespondWithJSON(httptest.NewRecorder(), 200, nil); err != nil {
		t.Fatalf("a nil payload: %v", err)
	}
}

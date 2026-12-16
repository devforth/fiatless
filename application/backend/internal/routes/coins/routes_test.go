package coins

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

func newCoinRouter(t *testing.T) (*routes.Router, *gorm.DB) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	router := routes.NewRouter()
	NewHandler(repositories.NewRepositories(db)).Register(router)
	return router, db
}

func call(t *testing.T, router http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request = testutil.AsAPIKey(t, request, "console")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var decoded map[string]any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("%s %s: body %q is not JSON: %v", method, path, response.Body.String(), err)
		}
	}
	return response.Code, decoded
}

func coinRows(t *testing.T, db *gorm.DB, code string) int64 {
	t.Helper()
	var count int64
	query := db.Table("coins")
	if code != "" {
		query = query.Where("code = ?", code)
	}
	if err := query.Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func errorText(body map[string]any) string {
	detail, _ := body["error"].(map[string]any)
	text, _ := detail["message"].(string)
	return text
}

const validSources = `{"kraken":"USDXUSD","bitfinex":"tUSDXUSD","bitstamp":"usdxusd","gemini":"usdxusd","btse":"USDX-USD"}`

func TestCreateCoinRoundTripsThroughGetAsASeededCoinWould(t *testing.T) {
	router, db := newCoinRouter(t)
	status, created := call(t, router, "POST", "/api/v1/coins",
		`{"code":" Usdx ","name":" USD X ","symbol":" USDX ","logo_url":"/static/usdx.svg","rate_sources":`+validSources+`}`)
	if status != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", status, created)
	}
	wantID := constants.DeriveCoinID("usdx").String()
	want := map[string]any{"id": wantID, "code": "usdx", "name": "USD X", "symbol": "USDX", "logo_url": "/static/usdx.svg"}
	if !reflect.DeepEqual(created, want) {
		t.Fatalf("created = %v, want %v", created, want)
	}
	status, list := call(t, router, "GET", "/api/v1/coins", "")
	if status != http.StatusOK || !reflect.DeepEqual(list, map[string]any{"data": []any{want}}) {
		t.Fatalf("GET list: status %d body %v", status, list)
	}

	var meta string
	if err := db.Raw("SELECT rate_sources::text FROM coins WHERE id = ?", wantID).Scan(&meta).Error; err != nil {
		t.Fatal(err)
	}
	var stored, sources map[string]any
	if err := json.Unmarshal([]byte(meta), &stored); err != nil {
		t.Fatalf("rate_sources %q: %v", meta, err)
	}
	if err := json.Unmarshal([]byte(validSources), &sources); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, sources) {
		t.Fatalf("rate_sources = %v, want %v", stored, sources)
	}

	status, bare := call(t, router, "POST", "/api/v1/coins", `{"code":"bare","name":"Bare","symbol":"BARE"}`)
	if status != http.StatusCreated || bare["logo_url"] != nil {
		t.Fatalf("bare coin = %d %v, want 201 with a null logo_url", status, bare)
	}
	if err := db.Raw("SELECT rate_sources::text FROM coins WHERE code = 'bare'").Scan(&meta).Error; err != nil {
		t.Fatal(err)
	}
	if meta != `{}` {
		t.Fatalf("bare rate_sources = %s", meta)
	}
	status, list = call(t, router, "GET", "/api/v1/coins", "")
	if coins, _ := list["data"].([]any); status != http.StatusOK || len(coins) != 2 {
		t.Fatalf("GET list = %d %v, want both coins", status, list)
	}
	for _, query := range []string{"?includeInactive=true", "?include_inactive=true"} {
		if status, refused := call(t, router, "GET", "/api/v1/coins"+query, ""); status != http.StatusBadRequest {
			t.Fatalf("GET list%s = %d %v, want 400", query, status, refused)
		}
	}
}

func TestCreateCoinDuplicateCodeIsA409NamingIt(t *testing.T) {
	router, db := newCoinRouter(t)
	if status, body := call(t, router, "POST", "/api/v1/coins", `{"code":"usdx","name":"USD X","symbol":"USDX"}`); status != http.StatusCreated {
		t.Fatalf("first create: status %d body %v", status, body)
	}
	for _, spelling := range []string{`"usdx"`, `" USDX "`} {
		status, refused := call(t, router, "POST", "/api/v1/coins", `{"code":`+spelling+`,"name":"Other","symbol":"OTHER"}`)
		if status != http.StatusConflict {
			t.Fatalf("code %s: status = %d, body = %v, want 409", spelling, status, refused)
		}
		if text := errorText(refused); !strings.Contains(text, `"usdx"`) {
			t.Fatalf("code %s: 409 body %q does not name the code", spelling, text)
		}
	}
	if n := coinRows(t, db, "usdx"); n != 1 {
		t.Fatalf("usdx rows = %d, want 1", n)
	}
}

func TestCreateCoinRefusesEachMappingTheCollectorCouldNotFetch(t *testing.T) {
	router, db := newCoinRouter(t)
	for _, wrong := range []struct{ provider, instrument, why string }{
		{"kraken", "btcusd", "lowercase"},
		{"kraken", "", "empty"},
		{"bitfinex", "BTCUSD", "no leading t"},
		{"bitstamp", "BTCUSD", "uppercase"},
		{"gemini", "tBTCUSD", "Bitfinex spelling"},
		{"btse", "BTCUSD", "no hyphen"},
		{"coinranking", "Qwsogvtv82FCd", "retired"},
		{"binance", "BTCUSDT", "no adapter"},
	} {
		body := fmt.Sprintf(`{"code":"btc2","name":"B","symbol":"B","rate_sources":{%q:%q}}`, wrong.provider, wrong.instrument)
		status, refused := call(t, router, "POST", "/api/v1/coins", body)
		if status != http.StatusBadRequest {
			t.Errorf("%s %q (%s): status = %d, body = %v, want 400", wrong.provider, wrong.instrument, wrong.why, status, refused)
			continue
		}
		if text := errorText(refused); !strings.Contains(text, "rate_sources") || !strings.Contains(text, wrong.provider) {
			t.Errorf("%s %q: 400 body %q does not name the provider", wrong.provider, wrong.instrument, text)
		}
	}
	if n := coinRows(t, db, "btc2"); n != 0 {
		t.Fatalf("a refused mapping was stored: %d rows", n)
	}
}

// As the merchant API, a refusal quotes at most 100 characters of what it was sent.
func TestCreateCoinQuotesAtMostAHundredCharactersOfAProvider(t *testing.T) {
	router, _ := newCoinRouter(t)
	provider := strings.Repeat("p", 512<<10)
	status, refused := call(t, router, "POST", "/api/v1/coins",
		`{"code":"btc3","name":"B","symbol":"B","rate_sources":{"`+provider+`":"X"}}`)
	if text := errorText(refused); status != http.StatusBadRequest ||
		text != `rate_sources: unsupported rate provider "`+provider[:100]+`"` {
		t.Fatalf("status %d, refusal %.200q", status, text)
	}
}

func TestCreateCoinNormalisesTheCodeAndRefusesOtherShapes(t *testing.T) {
	router, db := newCoinRouter(t)
	longest := strings.Repeat("a", 64)
	for raw, want := range map[string]string{" ETH2 ": "eth2", "evm-137-native": "evm-137-native", "Us_dx": "us_dx", longest: longest} {
		status, created := call(t, router, "POST", "/api/v1/coins", fmt.Sprintf(`{"code":%q,"name":"n","symbol":"S"}`, raw))
		if status != http.StatusCreated || created["code"] != want || created["id"] != constants.DeriveCoinID(want).String() {
			t.Fatalf("code %q: status %d body %v, want code %q with its derived id", raw, status, created, want)
		}
	}
	for _, raw := range []string{"", "   ", "us dt", "usd,t", "-usd", "usd/t", "üsd", "usd.t", strings.Repeat("a", 65)} {
		status, refused := call(t, router, "POST", "/api/v1/coins", fmt.Sprintf(`{"code":%q,"name":"n","symbol":"S"}`, raw))
		if status != http.StatusBadRequest || !strings.HasPrefix(errorText(refused), "code must be") {
			t.Errorf("code %q: status %d body %v, want 400 naming the code", raw, status, refused)
		}
	}
	if n := coinRows(t, db, ""); n != 4 {
		t.Fatalf("coins rows = %d, want the 4 accepted spellings only", n)
	}
}

func TestCreateCoinRefusesMalformedBodiesAndForeignLogos(t *testing.T) {
	router, db := newCoinRouter(t)
	for name, body := range map[string]string{
		"null":                       `null`,
		"empty":                      ``,
		"truncated":                  `{"code":`,
		"numeric code":               `{"code":1}`,
		"unknown field":              `{"code":"x","name":"n","symbol":"S","extra":1}`,
		"missing name":               `{"code":"x","symbol":"S"}`,
		"blank symbol":               `{"code":"x","name":"n","symbol":"  "}`,
		"symbol too long":            `{"code":"x","name":"n","symbol":"` + strings.Repeat("S", 101) + `"}`,
		"rate_sources not an object": `{"code":"x","name":"n","symbol":"S","rate_sources":["kraken"]}`,
		"instrument not a string":    `{"code":"x","name":"n","symbol":"S","rate_sources":{"kraken":1}}`,
	} {
		if status, refused := call(t, router, "POST", "/api/v1/coins", body); status != http.StatusBadRequest {
			t.Errorf("%s: status = %d, body = %v, want 400", name, status, refused)
		}
	}
	for _, logo := range []string{
		"https://evil.example/x.svg", "/static/../x.svg", "/static/X.svg", "x.svg",
		"/static/x.gif", "/static/x.svg ", "/static/a/b.svg", "/static/x.svg?v=1",
	} {
		status, refused := call(t, router, "POST", "/api/v1/coins", fmt.Sprintf(`{"code":"x","name":"n","symbol":"S","logo_url":%q}`, logo))
		if status != http.StatusBadRequest || !strings.HasPrefix(errorText(refused), "logo_url") {
			t.Errorf("logo %q: status %d body %v, want 400 naming logo_url", logo, status, refused)
		}
	}
	if n := coinRows(t, db, ""); n != 0 {
		t.Fatalf("a refused body was stored: %d rows", n)
	}
	for i, logo := range []string{"", "/static/x.svg", "/static/x-1_2.png"} {
		status, created := call(t, router, "POST", "/api/v1/coins", fmt.Sprintf(`{"code":"x%d","name":"n","symbol":"S","logo_url":%q}`, i, logo))
		var want any = logo
		if logo == "" {
			want = nil
		}
		if status != http.StatusCreated || created["logo_url"] != want {
			t.Errorf("logo %q: status %d body %v, want 201 echoing it, null for none", logo, status, created)
		}
	}
}

// Every ledger:read key reads a coin's name and symbol back: each is 1 to its column's characters, with nothing that
// reorders or hides what a reader sees, and one the column would refuse is a 400, not a 500.
func TestCreateCoinHoldsItsNameAndSymbolToThePrintableRule(t *testing.T) {
	router, db := newCoinRouter(t)
	override, replacement := string(rune(0x202e)), string(rune(0xfffd))
	for name, test := range map[string]struct{ field, members string }{
		"a name of 256 characters":  {"name", `"name":"` + strings.Repeat("é", 256) + `","symbol":"S"`},
		"a NUL in the name":         {"name", `"name":"a\u0000b","symbol":"S"`},
		"a bidi override name":      {"name", `"name":"` + override + `USD","symbol":"S"`},
		"a replacement character":   {"name", `"name":"caf` + replacement + `","symbol":"S"`},
		"a symbol of 51 characters": {"symbol", `"name":"n","symbol":"` + strings.Repeat("S", 51) + `"`},
		"a line feed in the symbol": {"symbol", `"name":"n","symbol":"S\nT"`},
	} {
		status, refused := call(t, router, "POST", "/api/v1/coins", `{"code":"x",`+test.members+`}`)
		if status != http.StatusBadRequest || !strings.HasPrefix(errorText(refused), test.field+" must be") {
			t.Errorf("%s: status %d body %v, want 400 naming %s", name, status, refused, test.field)
		}
	}
	if n := coinRows(t, db, ""); n != 0 {
		t.Fatalf("a refused name or symbol was stored: %d rows", n)
	}
	status, created := call(t, router, "POST", "/api/v1/coins",
		`{"code":"x","name":"`+strings.Repeat("é", 255)+`","symbol":"`+strings.Repeat("Ü", 50)+`"}`)
	if status != http.StatusCreated || created["name"] != strings.Repeat("é", 255) {
		t.Fatalf("a name of 255 and a symbol of 50 characters: status %d body %v, want 201", status, created)
	}
}

// The console's row names the person; the backend's names the key, in the transaction that created the coin.
func TestCreateCoinRecordsTheKeyThatCreatedIt(t *testing.T) {
	router, db := newCoinRouter(t)
	audits := func() []string {
		var rows []string
		if err := db.Raw(`SELECT actor_id || ' ' || (after_state->>'id') FROM audit_events
			WHERE action = 'coin.create' AND target_id = 'usdx'`).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
	for _, body := range []string{
		`{"code":"usdx","name":"USD X","symbol":"USDX","CODE":"btc"}`,
		`{"code":"usdx","name":"USD X","symbol":"USDX","rate_sources":{"kraken":"USDXUSD","kraken":"XBTUSD"}}`,
	} {
		if status, refused := call(t, router, "POST", "/api/v1/coins", body); status != http.StatusBadRequest {
			t.Fatalf("%s = %d %v, want 400", body, status, refused)
		}
	}
	if status, body := call(t, router, "POST", "/api/v1/coins", `{"code":"usdx","name":"USD X","symbol":"USDX"}`); status != http.StatusCreated {
		t.Fatalf("create: status %d body %v", status, body)
	}
	if status, _ := call(t, router, "POST", "/api/v1/coins", `{"code":"usdx","name":"Other","symbol":"OTHER"}`); status != http.StatusConflict {
		t.Fatalf("a second usdx = %d, want 409", status)
	}
	if rows := audits(); len(rows) != 1 || rows[0] != "operator:console "+constants.DeriveCoinID("usdx").String() {
		t.Fatalf("coin.create rows %q, want one naming operator:console and the coin", rows)
	}
}

// Each answer of the price-source door: the mapping as stored, or the refusal's status in the API's words.
func TestSetRateSourcesAnswersEachOutcome(t *testing.T) {
	router, db := newCoinRouter(t)
	for _, body := range []string{
		`{"code":"usdx","name":"USD X","symbol":"USDX"}`,
		`{"code":"usdy","name":"USD Y","symbol":"USDY","rate_sources":{"btse":"USDY-USD"}}`,
	} {
		if status, created := call(t, router, "POST", "/api/v1/coins", body); status != http.StatusCreated {
			t.Fatalf("create: status %d body %v", status, created)
		}
	}
	path := "/api/v1/coins/" + constants.DeriveCoinID("usdx").String() + "/rate-sources"
	status, set := call(t, router, "POST", path, `{"rate_sources":{"kraken":"USDXUSD","gemini":""},"reason":"listed on Kraken"}`)
	if status != http.StatusOK || set["code"] != "usdx" ||
		!reflect.DeepEqual(set["rate_sources"], map[string]any{"kraken": "USDXUSD"}) {
		t.Fatalf("set = %d %v", status, set)
	}
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{path, `{"rate_sources":{"kraken":"usdxusd"},"reason":"r"}`, http.StatusBadRequest},
		{path, `{"rate_sources":{"binance":"USDXUSDT"},"reason":"r"}`, http.StatusBadRequest},
		{path, `{"reason":"r"}`, http.StatusBadRequest},
		{path, `{"rate_sources":{},"reason":"r","code":"x"}`, http.StatusBadRequest},
		{path, `{"rate_sources":{"btse":"USDY-USD"},"reason":"r"}`, http.StatusConflict},
		{"/api/v1/coins/not-a-uuid/rate-sources", `{"rate_sources":{},"reason":"r"}`, http.StatusBadRequest},
		{"/api/v1/coins/" + constants.DeriveCoinID("nope").String() + "/rate-sources",
			`{"rate_sources":{},"reason":"r"}`, http.StatusNotFound},
	} {
		if status, body := call(t, router, "POST", tc.path, tc.body); status != tc.status {
			t.Errorf("%s %s = %d %v, want %d", tc.path, tc.body, status, body, tc.status)
		}
	}
	var sources string
	if err := db.Raw(`SELECT rate_sources::text FROM coins WHERE code = 'usdx'`).Scan(&sources).Error; err != nil {
		t.Fatal(err)
	}
	if sources != `{"kraken": "USDXUSD"}` {
		t.Fatalf("a refused call changed the sources to %s", sources)
	}
}

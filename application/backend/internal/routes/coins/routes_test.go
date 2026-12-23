package coins

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type coinAPI struct {
	router *routes.Router
	db     *gorm.DB
}

func newCoinRouter(t *testing.T) (coinAPI, *gorm.DB) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	router := routes.NewRouter()
	NewHandler(repositories.NewRepositories(db)).Register(router)
	return coinAPI{router: router, db: db}, db
}

// As the console sends a change: its audit row first, recording the body as sent, then the call naming the row. A body
// the trail cannot hold (a NUL) is never sent by the console; it reaches the backend's own checks bare.
func call(t *testing.T, api coinAPI, method, path, body string) (int, map[string]any) {
	t.Helper()
	var sent map[string]any
	if method != http.MethodPost || json.Unmarshal([]byte(body), &sent) != nil || !strings.HasPrefix(body, "{") ||
		strings.Contains(body, `\u0000`) {
		return callBare(t, api, method, path, body)
	}
	field := func(name string, empty any) any {
		if value, ok := sent[name]; ok {
			return value
		}
		return empty
	}
	var event uuid.UUID
	if id, ok := strings.CutSuffix(strings.TrimPrefix(path, "/api/v1/coins/"), "/rate-sources"); ok {
		event = testutil.ConsoleAuditEvent(t, api.db, "admin_console.coins.price_sources", "coin", id,
			map[string]any{"rate_sources": sent["rate_sources"], "reason": field("reason", "")})
	} else {
		// The target as the console names it: the code the backend will keep, "unspecified" for none.
		code, _ := sent["code"].(string)
		target := strings.ToLower(strings.TrimSpace(code))
		if target == "" {
			target = "unspecified"
		}
		event = testutil.ConsoleAuditEvent(t, api.db, "admin_console.coins.create", "coin",
			target, map[string]any{"code": field("code", ""), "name": field("name", ""),
				"symbol": field("symbol", ""), "logo_url": field("logo_url", ""),
				"rate_sources": field("rate_sources", map[string]any{})})
	}
	return callBare(t, api, method, path, strings.Replace(body, "{", `{"console_audit_event_id":"`+event.String()+`",`, 1))
}

func callBare(t *testing.T, api coinAPI, method, path, body string) (int, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request = testutil.AsAPIKey(t, request, "console")
	response := httptest.NewRecorder()
	api.router.ServeHTTP(response, request)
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
	wantID := chainids.DeriveCoinID("usdx").String()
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

// The price edit's own answer: the collector drops both coins of a shared instrument, so the create would unprice the
// first.
func TestCreateCoinOnAnotherCoinsPriceSourceIsTheEditsConflict(t *testing.T) {
	router, db := newCoinRouter(t)
	for _, body := range []string{
		`{"code":"usdx","name":"USD X","symbol":"USDX","rate_sources":` + validSources + `}`,
		`{"code":"bare","name":"Bare","symbol":"BARE"}`,
	} {
		if status, created := call(t, router, "POST", "/api/v1/coins", body); status != http.StatusCreated {
			t.Fatalf("create: status %d body %v", status, created)
		}
	}
	const sources = `"rate_sources":{"btse":"USDX-USD"}`
	status, refused := call(t, router, "POST", "/api/v1/coins", `{"code":"usdx2","name":"USD X","symbol":"USDX",`+sources+`}`)
	editStatus, edit := call(t, router, "POST", "/api/v1/coins/"+chainids.DeriveCoinID("bare").String()+"/rate-sources",
		`{`+sources+`,"reason":"r"}`)
	if status != http.StatusConflict || editStatus != http.StatusConflict || errorText(refused) != errorText(edit) ||
		!strings.Contains(errorText(refused), "USDX-USD already prices the coin usdx") {
		t.Fatalf("create = %d %v, edit = %d %v; want one 409 naming usdx", status, refused, editStatus, edit)
	}
	if n := coinRows(t, db, "usdx2"); n != 0 {
		t.Fatalf("a refused coin was stored: %d rows", n)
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
		if status != http.StatusCreated || created["code"] != want || created["id"] != chainids.DeriveCoinID(want).String() {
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

// The backend's row names the person the console's row names and the key that called, in the transaction that created
// the coin.
func TestCreateCoinRecordsThePersonAndTheKeyThatCreatedIt(t *testing.T) {
	router, db := newCoinRouter(t)
	audits := func() []string {
		var rows []string
		if err := db.Raw(`SELECT actor_id || ' ' || (metadata->>'api_key') || ' ' || (after_state->>'id')
			FROM audit_events WHERE action = 'coin.create' AND target_id = 'usdx'`).Scan(&rows).Error; err != nil {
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
	if rows := audits(); len(rows) != 1 ||
		rows[0] != "owner@example.test operator:console "+chainids.DeriveCoinID("usdx").String() {
		t.Fatalf("coin.create rows %q, want one naming the person, operator:console and the coin", rows)
	}
}

// A price source is a payout limit control, so neither door takes a bare key: no console row, a row recording another
// decision, another door's row and a row already used are each refused, and nothing changes.
func TestABareKeyNeitherCreatesACoinNorChangesItsPriceSources(t *testing.T) {
	api, db := newCoinRouter(t)
	if status, created := call(t, api, "POST", "/api/v1/coins", `{"code":"usdx","name":"USD X","symbol":"USDX"}`); status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, created)
	}
	coin := chainids.DeriveCoinID("usdx").String()
	path := "/api/v1/coins/" + coin + "/rate-sources"
	const sources = `{"rate_sources":{"bitstamp":"shibusd","gemini":"shibusd"},"reason":"fix"}`
	row := func(action, target string, after map[string]any) string {
		return testutil.ConsoleAuditEvent(t, db, action, "coin", target, after).String()
	}
	asked := map[string]any{"rate_sources": map[string]any{"bitstamp": "shibusd", "gemini": "shibusd"}, "reason": "fix"}
	bound := func(event string) string {
		return strings.Replace(sources, "{", `{"console_audit_event_id":"`+event+`",`, 1)
	}
	for name, body := range map[string]string{
		"no console row":          sources,
		"a row that is not there": bound(uuid.NewString()),
		"a row of other sources": bound(row("admin_console.coins.price_sources", coin,
			map[string]any{"rate_sources": map[string]any{"bitstamp": "ethusd"}, "reason": "fix"})),
		"a row of another coin": bound(row("admin_console.coins.price_sources", uuid.NewString(), asked)),
		"another door's row":    bound(row("admin_console.coins.create", coin, asked)),
	} {
		if status, refused := callBare(t, api, "POST", path, body); status != http.StatusBadRequest {
			t.Errorf("%s = %d %v, want 400", name, status, refused)
		}
	}
	used := bound(row("admin_console.coins.price_sources", coin, asked))
	if status, set := callBare(t, api, "POST", path, used); status != http.StatusOK {
		t.Fatalf("the console's own row = %d %v", status, set)
	}
	if status, refused := callBare(t, api, "POST", path, used); status != http.StatusBadRequest ||
		!strings.Contains(errorText(refused), "already used") {
		t.Fatalf("the row again = %d %v, want 400 naming it used", status, refused)
	}
	var person string
	if err := db.Raw(`SELECT actor_id FROM audit_events WHERE action = 'coin.rate_sources'`).Scan(&person).Error; err != nil ||
		person != "owner@example.test" {
		t.Fatalf("the change names %q (%v), want the console row's person", person, err)
	}
	for name, body := range map[string]string{
		"a bare create": `{"code":"usdy","name":"USD Y","symbol":"USDY"}`,
		"a create naming another coin's row": strings.Replace(`{"code":"usdy","name":"USD Y","symbol":"USDY"}`, "{",
			`{"console_audit_event_id":"`+row("admin_console.coins.create", "usdz", map[string]any{"code": "usdy",
				"name": "USD Y", "symbol": "USDY", "logo_url": "", "rate_sources": map[string]any{}})+`",`, 1),
	} {
		if status, refused := callBare(t, api, "POST", "/api/v1/coins", body); status != http.StatusBadRequest {
			t.Errorf("%s = %d %v, want 400", name, status, refused)
		}
	}
	if n := coinRows(t, db, "usdy"); n != 0 {
		t.Fatalf("a refused create stored %d coins", n)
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
	path := "/api/v1/coins/" + chainids.DeriveCoinID("usdx").String() + "/rate-sources"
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
		{"/api/v1/coins/" + chainids.DeriveCoinID("nope").String() + "/rate-sources",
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

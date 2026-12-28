package publicapi

import (
	"encoding"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes/assets"
	"github.com/devforth/fiatless/application/backend/internal/routes/blockchains"
	"github.com/devforth/fiatless/application/backend/internal/routes/coins"
	"github.com/devforth/fiatless/application/backend/internal/routes/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/routes/transactions"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

const (
	openAPISpecPath  = "api/fiatless-v1.yaml"
	operatorSpecPath = "api/fiatless-operator.yaml"
	// The module path: the enum rule reads only its own packages' constants.
	modulePath = "github.com/devforth/fiatless/application/backend/"
)

// Request and 2xx response Go types per operation; every other JSON response is errors, apperr.Envelope when nil.
type openAPIBodies struct {
	request   any
	responses map[string]any
	errors    any
	// Every map its handler sends is made, so none encodes as null.
	madeMaps bool
}

// The store builds the 201 and 202 bodies; TestStoreBuiltBodiesMatchTheSpec validates what it sends.
var openAPIOperationBodies = map[string]openAPIBodies{
	"listNetworks":     {responses: map[string]any{"200": pageEnvelope[networkResponse]{}}},
	"listAssets":       {responses: map[string]any{"200": pageEnvelope[assetResponse]{}}},
	"listRates":        {responses: map[string]any{"200": ratesResponse{}}},
	"listCoins":        {responses: map[string]any{"200": coins.CoinsResponse{}}},
	"getKey":           {responses: map[string]any{"200": keyResponse{}}},
	"createWallet":     {request: createWalletRequest{}, responses: map[string]any{"200": walletResponse{}, "201": walletResponse{}}},
	"listWallets":      {responses: map[string]any{"200": pageEnvelope[walletResponse]{}}},
	"getWallet":        {responses: map[string]any{"200": walletResponse{}}},
	"listBalances":     {responses: map[string]any{"200": balancesResponse{}}},
	"listTransactions": {responses: map[string]any{"200": pageEnvelope[transactionResponse]{}}},
	"getTransaction":   {responses: map[string]any{"200": transactionResponse{}}},
	"createPayout":     {request: createWithdrawalRequest{}, responses: map[string]any{"202": withdrawalResponse{}}},
	"getPayout":        {responses: map[string]any{"200": withdrawalResponse{}}},
	"listPayouts":      {responses: map[string]any{"200": pageEnvelope[withdrawalResponse]{}}},
	"registerWebhookEndpoint": {request: registerWebhookEndpointRequest{}, responses: map[string]any{
		"200": webhookEndpointResponse{}, "201": webhookEndpointWithSecretResponse{},
	}},
	"decideHeldPayment":           {request: heldPaymentDecisionRequest{}, responses: map[string]any{"200": heldPaymentResponse{}}},
	"listWebhookEndpoints":        {responses: map[string]any{"200": pageEnvelope[webhookEndpointResponse]{}}},
	"updateWebhookEndpoint":       {request: webhookEndpointSettingsRequest{}, responses: map[string]any{"200": webhookEndpointResponse{}}},
	"disableWebhookEndpoint":      {responses: map[string]any{"200": webhookEndpointResponse{}}},
	"rotateWebhookEndpointSecret": {responses: map[string]any{"200": webhookEndpointWithSecretResponse{}}},
	"sendWebhookTestEvent":        {responses: map[string]any{"201": webhookDeliveryResponse{}}},
	"listWebhookDeliveries":       {responses: map[string]any{"200": pageEnvelope[webhookDeliveryResponse]{}}},
	"getWebhookDelivery":          {responses: map[string]any{"200": webhookDeliveryDetailResponse{}}},
	"replayWebhookDelivery": {responses: map[string]any{
		"200": webhookDeliveryResponse{}, "201": webhookDeliveryResponse{},
	}},
}

// The 409 the doors outside this package send from their refuse: the envelope, its reason as the code, no field.
type doorRefusal struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	RequestID string `json:"request_id"`
}

// api/fiatless-operator.yaml's operations.
var operatorOperationBodies = map[string]openAPIBodies{
	"listRateSources":    {responses: map[string]any{"200": rateSourcesResponse{}}},
	"setRateSourceState": {request: setRateSourceRequest{}, responses: map[string]any{"200": sourceStateResponse{}}},
	// Prometheus text: no JSON body, but its errors are the envelope.
	"getMetrics":        {},
	"getTreasury":       {responses: map[string]any{"200": treasuryOverviewResponse{}}},
	"estimatePayoutFee": {responses: map[string]any{"200": payoutFeeEstimateResponse{}}},
	// One refusal body on every door here; a refused Count also names its not-settled reason.
	"countTreasury": {request: countTreasuryRequest{}, responses: map[string]any{
		"201": ops.TreasuryCount{}, "409": refusalBody{},
	}},
	"confirmPaidPayout": {request: payoutPaidByRequest{}, responses: map[string]any{
		"200": ops.PaidPayout{}, "409": refusalBody{},
	}},
	"failPayout": {request: failPayoutRequest{}, responses: map[string]any{
		"200": ops.FailedPayout{}, "409": refusalBody{},
	}},
	"releaseRepeatedPayout": {request: consoleDoorRequest{}, responses: map[string]any{
		"200": ops.ReleasedRepeatedPayout{}, "409": refusalBody{},
	}},
	"getPayoutSends": {responses: map[string]any{"200": ops.PayoutSends{}}},
	"setPayoutSends": {request: payoutSendsRequest{}, responses: map[string]any{
		"200": ops.PayoutSends{}, "409": refusalBody{},
	}},
	"clearNetworkHalt": {request: consoleDoorRequest{}, responses: map[string]any{
		"200": ops.ClearHaltResult{}, "409": refusalBody{},
	}},
	"skipUnreadable": {request: skipUnreadableRequest{}, responses: map[string]any{
		"200": ops.SkipUnreadableResult{}, "409": refusalBody{},
	}},
	"raiseDepositIndex": {request: raiseDepositIndexRequest{}, responses: map[string]any{
		"200": ops.RaisedDepositIndex{}, "409": refusalBody{},
	}},
	"resumeHistory": {request: consoleDoorRequest{}, responses: map[string]any{
		"200": ops.ResumedHistory{}, "409": refusalBody{},
	}},
	"setAssetCapability": {request: assetCapabilityRequest{}, responses: map[string]any{
		"200": ops.AssetCapabilities{}, "409": refusalBody{},
	}},
	"getPayoutApproval": {responses: map[string]any{"200": payoutApprovalSettings{}}},
	"setPayoutApproval": {request: setPayoutApprovalRequest{}, responses: map[string]any{"200": payoutApprovalSettings{}}},
	"approvePayout": {request: consoleDoorRequest{}, responses: map[string]any{
		"200": ops.PayoutDecision{}, "409": refusalBody{},
	}},
	"answerHeldPayment": {request: answerHeldPaymentRequest{}, responses: map[string]any{"200": heldPaymentAnswer{}}},
	"rejectPayout": {request: rejectPayoutRequest{}, responses: map[string]any{
		"200": ops.PayoutDecision{}, "409": refusalBody{},
	}},
	"creditDepositGap": {request: creditDepositGapRequest{}, responses: map[string]any{
		"200": ops.DepositGapCredit{}, "201": ops.DepositGapCredit{}, "409": refusalBody{},
	}},
	"fillNonceGap": {request: fillNonceGapRequest{}, responses: map[string]any{
		"200": ops.RequestedNonceFill{}, "409": refusalBody{},
	}},
	"reverseGapCredit": {request: reverseGapCreditRequest{}, responses: map[string]any{
		"200": ops.ReversedGapCredit{}, "409": refusalBody{},
	}},
	"listTreasuryBindings": {responses: map[string]any{"200": treasuryBindingsResponse{}}},
	// The door makes its removed counts before it reads them in.
	"startNetworkOver": {madeMaps: true, request: startOverRequest{}, responses: map[string]any{
		"200": ops.ReboundTreasury{}, "409": refusalBody{},
	}},

	"sweepNow": {request: sweeps.SweepNowRequest{}, responses: map[string]any{
		"200": sweeps.SweepNowResponse{}, "409": doorRefusal{},
	}},
	"listSweeps":      {responses: map[string]any{"200": sweeps.SweepsResponse{}}},
	"listSweepAssets": {responses: map[string]any{"200": sweeps.AssetsResponse{}}},
	"setSweepPolicy": {request: sweeps.SetAssetPolicyRequest{}, responses: map[string]any{
		"200": sweeps.AssetPolicyResponse{}, "409": doorRefusal{},
	}},
	"setAutoSweep": {request: sweeps.SetNetworkSwitchRequest{}, responses: map[string]any{
		"200": sweeps.NetworkSwitchResponse{}, "409": doorRefusal{},
	}},
	"setConfirmationPolicy": {request: blockchains.SetConfirmationPolicyRequest{}, responses: map[string]any{
		"200": blockchains.SetConfirmationPolicyResponse{},
	}},
	"setFeePolicy": {request: blockchains.SetFeePolicyRequest{}, responses: map[string]any{
		"200": blockchains.FeePolicyChange{},
	}},
	"describeToken": {responses: map[string]any{"200": assets.DescribeResponse{}, "409": doorRefusal{}}},
	"admitToken": {request: assets.AdmitRequest{}, responses: map[string]any{
		"200": assets.AdmitResponse{}, "202": assets.AdmitResponse{}, "409": doorRefusal{},
	}},
	"enableToken": {request: assets.EnableRequest{}, responses: map[string]any{
		"200": assets.EnableResponse{}, "409": doorRefusal{},
	}},
	"createCoin": {request: coins.CreateCoinRequestBody{}, responses: map[string]any{"201": coins.CoinResponse{}}},
	"setCoinRateSources": {madeMaps: true, request: coins.SetRateSourcesRequestBody{}, responses: map[string]any{
		"200": ops.CoinRateSources{},
	}},
	"getBitcoinFlow": {responses: map[string]any{"200": transactions.FlowResponse{}}},

	"getWebhookPrivateAddresses": {responses: map[string]any{"200": webhookPrivateAddresses{}}},
	"setWebhookPrivateAddresses": {request: setWebhookPrivateAddressesRequest{}, responses: map[string]any{
		"200": webhookPrivateAddresses{},
	}},
}

func TestOpenAPISchemasMatchGoTypes(t *testing.T) {
	for path, table := range map[string]map[string]openAPIBodies{
		openAPISpecPath: openAPIOperationBodies, operatorSpecPath: operatorOperationBodies,
	} {
		if problems := checkOpenAPIBodies(loadSpecFile(t, path), table); len(problems) > 0 {
			t.Errorf("%s and the Go types disagree:\n%s", path, strings.Join(problems, "\n"))
		}
	}
}

func TestOpenAPISchemaCheckFailsOnAWrongTable(t *testing.T) {
	doc := loadOpenAPISpec(t)
	for _, tc := range []struct {
		name string
		edit func(map[string]openAPIBodies)
		want []string
	}{
		{"a payout read as a customer address", func(table map[string]openAPIBodies) {
			table["getWallet"] = openAPIBodies{responses: map[string]any{"200": withdrawalResponse{}}}
		}, []string{
			"GET /wallets/{id} 200.amount: Go sends it, the spec does not document it",
			"GET /wallets/{id} 200.assets: the spec documents it, Go has no such field",
		}},
		{"a documented operation without a row", func(table map[string]openAPIBodies) {
			delete(table, "listNetworks")
		}, []string{"listNetworks: documented, but no Go types are mapped"}},
		{"a row without an operation", func(table map[string]openAPIBodies) {
			table["listRefunds"] = openAPIBodies{}
		}, []string{"listRefunds: mapped in Go, absent from the spec"}},
		{"a status the spec does not document", func(table map[string]openAPIBodies) {
			table["getWallet"] = openAPIBodies{responses: map[string]any{"200": walletResponse{}, "203": walletResponse{}}}
		}, []string{"GET /wallets/{id} 203: mapped in Go, the spec documents no JSON body for it"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := maps.Clone(openAPIOperationBodies)
			tc.edit(table)
			problems := checkOpenAPIBodies(doc, table)
			for _, want := range tc.want {
				if !slices.Contains(problems, want) {
					t.Errorf("problems do not include %q:\n%s", want, strings.Join(problems, "\n"))
				}
			}
		})
	}
}

// Every code the API writes, this package's and apperr's kinds, is the specs' ErrorCode enum, and nothing else is.
func TestTheErrorCodesWrittenAreTheSpecsEnum(t *testing.T) {
	codes := typedStringConstants(".", "errorCode")
	for kind := apperr.Internal; kind <= apperr.Unavailable; kind++ {
		codes = append(codes, kind.Code())
	}
	slices.Sort(codes)
	codes = slices.Compact(codes)
	for _, path := range []string{openAPISpecPath, operatorSpecPath} {
		checker := &openAPIChecker{doc: loadSpecFile(t, path)}
		enum := checker.shape(map[string]any{"$ref": "#/components/schemas/ErrorCode"}).enum
		if want := slices.Sorted(slices.Values(enum)); !slices.Equal(codes, want) {
			t.Errorf("%s: Go writes the codes %v, its ErrorCode enum is %v", path, codes, want)
		}
	}
}

// Constants are read from source, so the rule runs on the real models package.
func TestOpenAPIEnumRuleComparesConstants(t *testing.T) {
	checker := &openAPIChecker{doc: loadOpenAPISpec(t), constants: map[string][]string{}}
	feePolicy := map[string]any{"$ref": "#/components/schemas/FeePolicy"}
	transactionStatus := map[string]any{"$ref": "#/components/schemas/TransactionStatus"}
	checker.compare(reflect.TypeFor[models.WithdrawalFeePolicy](), feePolicy, "matching", true)
	checker.compare(reflect.TypeFor[string](), feePolicy, "plain", true)
	checker.compare(reflect.TypeFor[models.ChainTransactionState](), transactionStatus, "other", true)
	if len(checker.problems) != 1 ||
		!strings.HasPrefix(checker.problems[0], "other: "+modulePath+"internal/models.ChainTransactionState constants [") ||
		!strings.HasSuffix(checker.problems[0], "the spec's enum [confirmed pending reverted]") {
		t.Fatalf("problems = %q, want exactly the chain states against the TransactionStatus enum", checker.problems)
	}
	// The API shows each chain state as one of the enum's statuses: detected and confirming are both pending.
	enum := checker.shape(transactionStatus).enum
	for _, state := range []models.ChainTransactionState{models.ChainTransactionStateDetected,
		models.ChainTransactionStateConfirming, models.ChainTransactionStateConfirmed, models.ChainTransactionStateReverted} {
		if status := repositories.TransactionStatus(state); !slices.Contains(enum, status) {
			t.Errorf("the chain state %s shows as %q, outside the TransactionStatus enum %v", state, status, enum)
		}
	}
}

// Summaries head the site's reference sections.
func TestOperationSummariesAreShort(t *testing.T) {
	for _, path := range []string{openAPISpecPath, operatorSpecPath} {
		for _, operation := range openAPIOperations(loadSpecFile(t, path)) {
			summary, _ := operation.node["summary"].(string)
			if words := strings.Fields(summary); len(words) == 0 || len(words) > 4 || strings.HasSuffix(summary, ".") {
				t.Errorf("%s: %s: summary %q, want one to four words and no full stop", path, operation.where, summary)
			}
		}
	}
}

// A malformed path id answers 400 on every route that takes one, and the spec documents it.
func TestAMalformedIDIsADocumented400(t *testing.T) {
	handler := newTestHandler(&fakePublicAPIStore{})
	for operationID, call := range map[string]apiHandler{
		"getWallet": handler.GetWallet, "getTransaction": handler.GetTransaction, "getPayout": handler.GetWithdrawal,
		"disableWebhookEndpoint": handler.DisableWebhookEndpoint, "rotateWebhookEndpointSecret": handler.RotateWebhookEndpointSecret,
		"replayWebhookDelivery": handler.ReplayWebhookDelivery,
		"confirmPaidPayout":     NewConsoleDoorsHandler(nil).PayoutPaidBy,
		"failPayout":            NewConsoleDoorsHandler(nil).FailPayout,
		"approvePayout":         NewPayoutApprovalHandler(nil, false).decide(true),
		"rejectPayout":          NewPayoutApprovalHandler(nil, false).decide(false),
		"answerHeldPayment":     handler.AnswerHeldPaymentAsOperator,
		"creditDepositGap":      NewDepositGapHandler(nil).Credit,
		"fillNonceGap":          NewConsoleDoorsHandler(nil).FillNonceGap,
		"reverseGapCredit":      NewConsoleDoorsHandler(nil).ReverseGapCredit,
	} {
		request := httptest.NewRequest(http.MethodPost, "/", nil)
		request.SetPathValue("id", "not-a-uuid")
		response := execute(t, call, withPublicAPIPrincipal(t, request))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400; body=%s", operationID, response.Code, response.Body.String())
		}
		assertMatchesSpec(t, operationID, response.Code, response.Body.Bytes())
	}
}

// The spec's amount pattern and the handler accept exactly the same strings.
func TestThePositiveAmountPatternMatchesTheHandler(t *testing.T) {
	doc := loadOpenAPISpec(t)
	schema := map[string]any{"$ref": "#/components/schemas/PositiveExactAmountString"}
	for _, amount := range []string{
		"1", "10", "0.1", "0.10", "0.000001", "125.500000",
		"0", "0.0", "00.1", "01", "-1", "+1", "1e3", "1.", ".5", " 1",
	} {
		documented := len(doc.Validate(amount, schema, "$")) == 0
		request := createWithdrawalRequest{
			Asset: uuid.NewString(), Amount: amount,
			Destination: withdrawalDestinationRequest{Address: "destination"}, ExternalID: "payout-1",
		}
		_, err := normalizeAndValidateWithdrawalRequest(&request)
		if documented != (err == nil) {
			t.Errorf("amount %q: the spec accepts it %v, the handler %v", amount, documented, err == nil)
		}
	}
}

// Every provider can back one price, so the spec's bounds must admit all five.
func TestARateFromEveryProviderMatchesTheSpec(t *testing.T) {
	now := time.Now().UTC()
	price := decimal.RequireFromString("64000.5")
	store := &fakeRateStore{now: now}
	for _, provider := range []string{"kraken", "bitfinex", "bitstamp", "gemini", "btse"} {
		store.observations = append(store.observations, rates.Observation{
			CoinCode: "btc", Provider: provider, Instrument: "BTCUSD",
			Price: price, SourceUpdatedAt: &now, ReceivedAt: now,
		})
	}
	store.catalogue = []string{"btc"}
	request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/admin/rates/sources", nil))
	response := execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).ListRateSources, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status %d; body=%s", response.Code, response.Body.String())
	}
	var body rateSourcesResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || len(body.Observations) != 5 ||
		slices.ContainsFunc(body.Observations, func(seen rateObservation) bool { return !seen.Contributes }) {
		t.Fatalf("the fixture must put all five providers behind one price: %s", response.Body.String())
	}
	assertMatchesSpec(t, "listRateSources", response.Code, response.Body.Bytes())
}

var openAPISpecs = map[string]func() (testutil.OpenAPIDocument, error){
	openAPISpecPath: sync.OnceValues(func() (testutil.OpenAPIDocument, error) {
		return testutil.LoadOpenAPIDocument(openAPISpecPath)
	}),
	operatorSpecPath: sync.OnceValues(func() (testutil.OpenAPIDocument, error) {
		return testutil.LoadOpenAPIDocument(operatorSpecPath)
	}),
}

func loadSpecFile(t *testing.T, path string) testutil.OpenAPIDocument {
	t.Helper()
	doc, err := openAPISpecs[path]()
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func loadOpenAPISpec(t *testing.T) testutil.OpenAPIDocument {
	t.Helper()
	return loadSpecFile(t, openAPISpecPath)
}

// Validates one response body against the schema the spec that documents the operation gives it.
func assertMatchesSpec(t *testing.T, operationID string, status int, body []byte) {
	t.Helper()
	var doc testutil.OpenAPIDocument
	var schema map[string]any
	for _, path := range []string{openAPISpecPath, operatorSpecPath} {
		for _, operation := range openAPIOperations(loadSpecFile(t, path)) {
			if operation.id == operationID {
				doc = loadSpecFile(t, path)
				response, _ := operation.node["responses"].(map[string]any)[strconv.Itoa(status)].(map[string]any)
				schema = jsonMediaSchema(doc, response)
			}
		}
	}
	if schema == nil {
		t.Fatalf("the spec documents no JSON body for %s %d", operationID, status)
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("%s %d: the body is not JSON: %v: %s", operationID, status, err, body)
	}
	if problems := doc.Validate(value, schema, "$"); len(problems) > 0 {
		t.Fatalf("%s %d: the body breaks the spec:\n%s\n%s", operationID, status, strings.Join(problems, "\n"), body)
	}
}

type openAPIOperation struct {
	id, where string
	node      map[string]any
}

func openAPIOperations(doc testutil.OpenAPIDocument) []openAPIOperation {
	var operations []openAPIOperation
	paths, _ := doc.Root["paths"].(map[string]any)
	for path, item := range paths {
		methods, _ := item.(map[string]any)
		for method, raw := range methods {
			node, _ := raw.(map[string]any)
			id, _ := node["operationId"].(string)
			operations = append(operations, openAPIOperation{id: id, where: strings.ToUpper(method) + " " + path, node: node})
		}
	}
	sort.Slice(operations, func(i, j int) bool { return operations[i].where < operations[j].where })
	return operations
}

func jsonMediaSchema(doc testutil.OpenAPIDocument, node map[string]any) map[string]any {
	if node == nil {
		return nil
	}
	resolved, err := doc.Resolve(node)
	if err != nil {
		return nil
	}
	content, _ := resolved["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	schema, _ := media["schema"].(map[string]any)
	return schema
}

func checkOpenAPIBodies(doc testutil.OpenAPIDocument, table map[string]openAPIBodies) []string {
	checker := &openAPIChecker{doc: doc, constants: map[string][]string{}}
	seen := map[string]bool{}
	for _, operation := range openAPIOperations(doc) {
		seen[operation.id] = true
		bodies, ok := table[operation.id]
		if !ok {
			checker.fail("%s: documented, but no Go types are mapped", operation.id)
			continue
		}
		checker.madeMaps = bodies.madeMaps
		errorType := reflect.TypeFor[apperr.Envelope]()
		if bodies.errors != nil {
			errorType = reflect.TypeOf(bodies.errors)
		}
		request, _ := operation.node["requestBody"].(map[string]any)
		switch schema := jsonMediaSchema(doc, request); {
		case schema != nil && bodies.request == nil:
			checker.fail("%s: the spec documents a request body, Go decodes none", operation.where)
		case schema == nil && bodies.request != nil:
			checker.fail("%s: Go decodes a body, the spec documents none", operation.where)
		case schema != nil:
			checker.compare(reflect.TypeOf(bodies.request), schema, operation.where+" request", false)
		}
		responses, _ := operation.node["responses"].(map[string]any)
		for status, response := range responses {
			node, _ := response.(map[string]any)
			schema := jsonMediaSchema(doc, node)
			goType, mapped := bodies.responses[status]
			switch {
			case schema == nil:
			case !strings.HasPrefix(status, "2") && !mapped:
				// Named by its $ref, so one shared envelope reports once.
				label, named := schema["$ref"].(string)
				if !named {
					label = operation.where + " " + status
				}
				checker.compare(errorType, schema, label, true)
			case !mapped:
				checker.fail("%s %s: documented, Go maps no type for it", operation.where, status)
			default:
				checker.compare(reflect.TypeOf(goType), schema, operation.where+" "+status, true)
			}
		}
		for status := range bodies.responses {
			node, _ := responses[status].(map[string]any)
			if jsonMediaSchema(doc, node) == nil {
				checker.fail("%s %s: mapped in Go, the spec documents no JSON body for it", operation.where, status)
			}
		}
	}
	for id := range table {
		if !seen[id] {
			checker.fail("%s: mapped in Go, absent from the spec", id)
		}
	}
	sort.Strings(checker.problems)
	return slices.Compact(checker.problems)
}

type openAPIChecker struct {
	doc       testutil.OpenAPIDocument
	constants map[string][]string
	problems  []string
	madeMaps  bool
}

func (c *openAPIChecker) fail(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

// Names both ways (embedded structs flattened) and types; responses also required, null and enums.
func (c *openAPIChecker) compare(goType reflect.Type, schema map[string]any, path string, response bool) {
	shape := c.shape(schema)
	kind, nullable, base, problem := jsonKind(goType)
	if problem != "" {
		c.fail("%s: %s", path, problem)
		return
	}
	if c.madeMaps && goType.Kind() == reflect.Map {
		nullable = false
	}
	if response && nullable && !shape.nullable && kind != "any" {
		c.fail("%s: Go can send null (%s), the spec does not allow it", path, goType)
	}
	if response && !nullable && shape.nullable {
		c.fail("%s: the spec allows null, Go never sends it (%s)", path, goType)
	}
	if shape.unconstrained || kind == "any" {
		return
	}
	if !shape.types[kind] {
		c.fail("%s: Go encodes %s (%s), the spec says %v", path, kind, goType, slices.Sorted(maps.Keys(shape.types)))
		return
	}
	if response && kind == "string" && shape.enum != nil && base.Name() != "" && strings.HasPrefix(base.PkgPath(), modulePath) {
		c.compareEnum(base, shape.enum, path)
	}
	switch kind {
	case "array":
		if shape.items == nil {
			c.fail("%s: the spec's array has no items", path)
			return
		}
		c.compare(base.Elem(), shape.items, path+"[]", response)
	case "object":
		if base.Kind() != reflect.Struct {
			return
		}
		fields := jsonFields(base)
		for _, field := range fields {
			property, documented := shape.properties[field.name]
			switch {
			case !documented && response:
				c.fail("%s.%s: Go sends it, the spec does not document it", path, field.name)
			case !documented:
				c.fail("%s.%s: Go accepts it, the spec does not document it", path, field.name)
			default:
				if response && !field.omitempty && !shape.required[field.name] {
					c.fail("%s.%s: Go always sends it, the spec marks it optional", path, field.name)
				}
				if response && field.omitempty && shape.required[field.name] {
					c.fail("%s.%s: the spec requires it, Go omits it when empty", path, field.name)
				}
				goType := field.goType
				if field.omitempty && goType.Kind() == reflect.Pointer {
					// encoding/json omits a nil pointer: it never sends null.
					goType = goType.Elem()
				}
				c.compare(goType, property, path+"."+field.name, response)
			}
		}
		for name := range shape.properties {
			if !slices.ContainsFunc(fields, func(field jsonField) bool { return field.name == name }) {
				c.fail("%s.%s: the spec documents it, Go has no such field", path, name)
			}
		}
	}
}

func (c *openAPIChecker) compareEnum(goType reflect.Type, enum []string, path string) {
	key := goType.PkgPath() + "." + goType.Name()
	values, loaded := c.constants[key]
	if !loaded {
		values = typedStringConstants(filepath.Join("..", "..", "..", strings.TrimPrefix(goType.PkgPath(), modulePath)), goType.Name())
		c.constants[key] = values
	}
	if want := slices.Sorted(slices.Values(enum)); !slices.Equal(values, want) {
		c.fail("%s: %s constants %v, the spec's enum %v", path, key, values, want)
	}
}

// Sorted values of the string constants declared with the named type in one package directory.
func typedStringConstants(dir, typeName string) []string {
	var values []string
	files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			return []string{"unparseable " + name}
		}
		for _, decl := range file.Decls {
			block, ok := decl.(*ast.GenDecl)
			if !ok || block.Tok != token.CONST {
				continue
			}
			for _, spec := range block.Specs {
				constant := spec.(*ast.ValueSpec)
				if ident, ok := constant.Type.(*ast.Ident); !ok || ident.Name != typeName {
					continue
				}
				for _, value := range constant.Values {
					if literal, ok := value.(*ast.BasicLit); ok && literal.Kind == token.STRING {
						text, _ := strconv.Unquote(literal.Value)
						values = append(values, text)
					}
				}
			}
		}
	}
	sort.Strings(values)
	return values
}

type schemaShape struct {
	types         map[string]bool
	nullable      bool
	unconstrained bool
	properties    map[string]map[string]any
	required      map[string]bool
	items         map[string]any
	enum          []string
}

// One view of a schema through $ref, allOf, oneOf and anyOf; a null branch or type makes it nullable.
func (c *openAPIChecker) shape(schema map[string]any) schemaShape {
	shape := schemaShape{types: map[string]bool{}, properties: map[string]map[string]any{}, required: map[string]bool{}}
	constrained := false
	var merge func(node map[string]any)
	merge = func(node map[string]any) {
		if resolved, err := c.doc.Resolve(node); err == nil {
			node = resolved
		}
		for _, key := range []string{"type", "const", "enum", "properties", "items", "allOf", "oneOf", "anyOf"} {
			if _, ok := node[key]; ok {
				constrained = true
			}
		}
		types, _ := node["type"].([]any)
		if single, ok := node["type"].(string); ok {
			types = []any{single}
		}
		for _, name := range types {
			if name == "null" {
				shape.nullable = true
			} else {
				shape.types[fmt.Sprint(name)] = true
			}
		}
		if value, ok := node["const"]; ok {
			shape.enum = []string{fmt.Sprint(value)}
		}
		if values, ok := node["enum"].([]any); ok {
			shape.enum = nil
			for _, value := range values {
				shape.enum = append(shape.enum, fmt.Sprint(value))
			}
		}
		properties, _ := node["properties"].(map[string]any)
		for name, property := range properties {
			shape.properties[name], _ = property.(map[string]any)
		}
		required, _ := node["required"].([]any)
		for _, name := range required {
			shape.required[fmt.Sprint(name)] = true
		}
		if items, ok := node["items"].(map[string]any); ok {
			shape.items = items
		}
		for _, key := range []string{"allOf", "oneOf", "anyOf"} {
			branches, _ := node[key].([]any)
			for _, branch := range branches {
				if branchSchema, ok := branch.(map[string]any); ok {
					merge(branchSchema)
				}
			}
		}
	}
	merge(schema)
	shape.unconstrained = !constrained
	return shape
}

type jsonField struct {
	name      string
	omitempty bool
	goType    reflect.Type
}

// The fields encoding/json writes: tagged names, "-" skipped, untagged embedded structs flattened.
func jsonFields(goType reflect.Type) []jsonField {
	var fields []jsonField
	for field := range goType.Fields() {
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" && options == "" {
			continue
		}
		embedded := field.Type
		if embedded.Kind() == reflect.Pointer {
			embedded = embedded.Elem()
		}
		if field.Anonymous && name == "" && embedded.Kind() == reflect.Struct {
			fields = append(fields, jsonFields(embedded)...)
			continue
		}
		if !field.IsExported() {
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields = append(fields, jsonField{name: name, omitempty: strings.Contains(options, "omitempty"), goType: field.Type})
	}
	return fields
}

var (
	jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
	// Types that encode themselves; any other one fails until someone says what it writes.
	knownJSONMarshalers = map[reflect.Type]string{
		reflect.TypeFor[time.Time]():          "string",
		reflect.TypeFor[uuid.UUID]():          "string",
		reflect.TypeFor[ledger.ExactAmount](): "string",
		reflect.TypeFor[decimal.Decimal]():    "string",
		reflect.TypeFor[json.RawMessage]():    "any",
	}
)

// The JSON type a Go type encodes to, whether it can encode null, and the type behind its pointers.
func jsonKind(goType reflect.Type) (kind string, nullable bool, base reflect.Type, problem string) {
	for goType.Kind() == reflect.Pointer {
		nullable = true
		goType = goType.Elem()
	}
	if known, ok := knownJSONMarshalers[goType]; ok {
		return known, nullable || known == "any", goType, ""
	}
	for _, marshaler := range []reflect.Type{jsonMarshalerType, textMarshalerType} {
		if goType.Implements(marshaler) || reflect.PointerTo(goType).Implements(marshaler) {
			return "", nullable, goType, fmt.Sprintf("%s encodes itself; add it to knownJSONMarshalers", goType)
		}
	}
	switch goType.Kind() {
	case reflect.String:
		return "string", nullable, goType, ""
	case reflect.Bool:
		return "boolean", nullable, goType, ""
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "integer", nullable, goType, ""
	case reflect.Float32, reflect.Float64:
		return "number", nullable, goType, ""
	case reflect.Slice:
		if goType.Elem().Kind() == reflect.Uint8 {
			return "string", nullable, goType, ""
		}
		// Handlers send an empty slice as []; the body validations catch a nil one.
		return "array", nullable, goType, ""
	case reflect.Array:
		return "array", nullable, goType, ""
	case reflect.Map:
		return "object", true, goType, ""
	case reflect.Struct:
		return "object", nullable, goType, ""
	case reflect.Interface:
		return "any", true, goType, ""
	}
	return "", nullable, goType, fmt.Sprintf("%s has no JSON mapping", goType)
}

// One example in the spec, with the schema it must satisfy.
type openAPIExample struct {
	kind, where string
	value       any
	schema      map[string]any
}

func TestOpenAPIExamplesValidate(t *testing.T) {
	doc := loadOpenAPISpec(t)
	kinds := map[string]int{}
	for _, path := range []string{openAPISpecPath, operatorSpecPath} {
		spec := loadSpecFile(t, path)
		for _, example := range openAPIExamples(spec.Root, "$") {
			kinds[example.kind]++
			if problems := spec.Validate(example.value, example.schema, path+" "+example.where); len(problems) > 0 {
				t.Errorf("an example breaks its schema:\n%s", strings.Join(problems, "\n"))
			}
		}
	}
	for _, kind := range []string{"schema", "schema examples", "schema example", "named examples", "parameter example"} {
		if kinds[kind] == 0 {
			t.Errorf("found no %s; the walk misses a kind of example (found %v)", kind, kinds)
		}
	}

	wrong := map[string]any{
		"value":   map[string]any{"type": "string", "enum": []any{"queued"}, "examples": []any{"queud"}},
		"format":  map[string]any{"type": "string", "format": "uuid", "examples": []any{"7"}},
		"keyword": map[string]any{"schema": map[string]any{"type": "string", "maxLenght": 1}},
	}
	found := openAPIExamples(wrong, "$")
	for _, example := range found {
		if len(doc.Validate(example.value, example.schema, example.where)) == 0 {
			t.Errorf("a wrong %s was accepted at %s", example.kind, example.where)
		}
	}
	if len(found) != len(wrong) {
		t.Errorf("found %d wrong examples and schemas, want %d: %+v", len(found), len(wrong), found)
	}
}

// A schema's example or examples list; a media type's or parameter's example or named examples.
func openAPIExamples(node any, where string) []openAPIExample {
	var found []openAPIExample
	switch typed := node.(type) {
	case []any:
		for i, item := range typed {
			found = append(found, openAPIExamples(item, fmt.Sprintf("%s[%d]", where, i))...)
		}
	case map[string]any:
		schema, carriesSchema := typed["schema"].(map[string]any)
		if carriesSchema {
			// Taken by any object, so a misspelled keyword fails even in a schema no example reaches.
			found = append(found, openAPIExample{"schema", where, map[string]any{},
				map[string]any{"properties": map[string]any{"schema": schema}}})
		}
		if example, ok := typed["example"]; ok {
			switch {
			case carriesSchema:
				found = append(found, openAPIExample{"parameter example", where + ".example", example, schema})
			case looksLikeSchema(typed):
				found = append(found, openAPIExample{"schema example", where + ".example", example, typed})
			}
		}
		switch examples := typed["examples"].(type) {
		case []any:
			if !carriesSchema && looksLikeSchema(typed) {
				for i, example := range examples {
					found = append(found, openAPIExample{"schema examples", fmt.Sprintf("%s.examples[%d]", where, i), example, typed})
				}
			}
		case map[string]any:
			if carriesSchema {
				for name, example := range examples {
					if value, ok := example.(map[string]any)["value"]; ok {
						found = append(found, openAPIExample{"named examples", where + ".examples." + name, value, schema})
					}
				}
			}
		}
		for key, child := range typed {
			if key != "example" && key != "examples" {
				found = append(found, openAPIExamples(child, where+"."+key)...)
			}
		}
	}
	return found
}

func looksLikeSchema(node map[string]any) bool {
	for _, key := range []string{"type", "$ref", "allOf", "oneOf", "anyOf", "properties", "enum", "const", "pattern", "format", "items"} {
		if _, ok := node[key]; ok {
			return true
		}
	}
	return false
}

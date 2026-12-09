package webhooks_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
)

// #region library
// verifyWithTheLibrary returns nil only for a request the install signed in the last 5 minutes.
// secret is the endpoint's whole "whsec_…" string; body is the raw request bytes, before any parsing.
func verifyWithTheLibrary(secret string, headers http.Header, body []byte) error {
	webhook, err := standardwebhooks.NewWebhook(secret)
	if err != nil {
		return err
	}
	return webhook.Verify(body, headers)
}

// #endregion library

type sentRequest struct {
	headers http.Header
	body    []byte
}

// The official Standard Webhooks library accepts what the worker sends, and refuses one changed byte, a stale
// timestamp and the scheme the install signed with before.
func TestTheOfficialLibraryVerifiesARealDelivery(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	sent := make(chan sentRequest, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err == nil {
			sent <- sentRequest{request.Header.Clone(), body}
		}
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	endpoint := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url) VALUES (?, ?)`,
		endpoint, server.URL+"/hook")
	emitEvents(t, db, 1)
	worker, _ := newLane(t, db, &merchant{Server: server})
	runLane(t, worker)
	var request sentRequest
	select {
	case request = <-sent:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker sent nothing")
	}
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("s"), 32))
	if err != nil {
		t.Fatal(err)
	}
	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}

	if err := verifyWithTheLibrary(secret, request.headers, request.body); err != nil {
		t.Fatalf("the library refused a delivery the worker signed: %v", err)
	}
	var envelope struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(request.body, &envelope); err != nil || request.headers.Get("webhook-id") != envelope.ID.String() {
		t.Fatalf("webhook-id %q, want the event id %s (%v)", request.headers.Get("webhook-id"), envelope.ID, err)
	}
	for _, gone := range []string{"X-Fiatless-Signature", "X-Fiatless-Event-Id"} {
		if value := request.headers.Get(gone); value != "" {
			t.Errorf("the delivery still carries %s: %q", gone, value)
		}
	}

	changed := bytes.Clone(request.body)
	changed[len(changed)/2] ^= 1
	stale := request.headers.Clone()
	staleAt := time.Now().Add(-6 * time.Minute)
	signature, err := signer.Sign(endpoint, 1, envelope.ID, staleAt, request.body)
	if err != nil {
		t.Fatal(err)
	}
	stale.Set("webhook-timestamp", strconv.FormatInt(staleAt.Unix(), 10))
	stale.Set("webhook-signature", signature)
	// The scheme before: X-Fiatless-Signature t=,w=,v1=, keyed by the whole secret string, its MAC in hex.
	oldSecret := "whsec_" + hex.EncodeToString(bytes.Repeat([]byte{0x5d}, 32))
	oldTimestamp := request.headers.Get("webhook-timestamp")
	oldMAC := hmac.New(sha256.New, []byte(oldSecret))
	oldMAC.Write([]byte(oldTimestamp + ".300."))
	oldMAC.Write(request.body)
	oldHeaders := http.Header{}
	oldHeaders.Set("X-Fiatless-Signature", "t="+oldTimestamp+",w=300,v1="+hex.EncodeToString(oldMAC.Sum(nil)))
	oldHeaders.Set("X-Fiatless-Event-Id", envelope.ID.String())
	oldInNewHeaders := request.headers.Clone()
	oldInNewHeaders.Set("webhook-signature", "v1,"+hex.EncodeToString(oldMAC.Sum(nil)))
	for name, refused := range map[string]struct {
		secret  string
		headers http.Header
		body    []byte
		want    error
	}{
		"one changed byte":          {secret, request.headers, changed, standardwebhooks.ErrNoMatchingSignature},
		"a stale timestamp":         {secret, stale, request.body, standardwebhooks.ErrMessageTooOld},
		"the old scheme's header":   {oldSecret, oldHeaders, request.body, standardwebhooks.ErrRequiredHeaders},
		"the old scheme's hex MAC":  {secret, oldInNewHeaders, request.body, standardwebhooks.ErrNoMatchingSignature},
		"the old secret as its key": {oldSecret, request.headers, request.body, standardwebhooks.ErrNoMatchingSignature},
		"another endpoint's secret": {mustSecret(t, signer, uuid.New()), request.headers, request.body,
			standardwebhooks.ErrNoMatchingSignature},
	} {
		if err := verifyWithTheLibrary(refused.secret, refused.headers, refused.body); !errors.Is(err, refused.want) {
			t.Errorf("%s: the library answered %v, want %v", name, err, refused.want)
		}
	}
}

func mustSecret(t *testing.T, signer *webhooks.Signer, endpoint uuid.UUID) string {
	t.Helper()
	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

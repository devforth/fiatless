package webhooks_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
)

// #region verify
// verifyFiatlessSignature returns nil only for a request the install signed, as Standard Webhooks checks one.
// secret is the whole "whsec_…" string; body is the raw request bytes, before any parsing.
func verifyFiatlessSignature(secret string, headers http.Header, body []byte, now time.Time) error {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	id, timestamp := headers.Get("webhook-id"), headers.Get("webhook-timestamp")
	signedAt, errT := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || id == "" || errT != nil || headers.Get("webhook-signature") == "" {
		return errors.New("malformed signature")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	matched := false
	for _, entry := range strings.Fields(headers.Get("webhook-signature")) {
		version, signature, _ := strings.Cut(entry, ",")
		matched = matched || version == "v1" && hmac.Equal([]byte(signature), []byte(expected))
	}
	if !matched {
		return errors.New("signature mismatch")
	}
	if skew := now.Unix() - signedAt; skew > 300 || skew < -300 {
		return errors.New("signature expired")
	}
	return nil
}

// #endregion verify

const signatureVectorPath = "../../api/webhook-signature-vector.json"

type signatureVector struct {
	Secret  string            `json:"secret"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Now     int64             `json:"now"`
}

func (v signatureVector) header() http.Header {
	header := http.Header{}
	for name, value := range v.Headers {
		header.Set(name, value)
	}
	return header
}

func loadSignatureVector(t *testing.T) (signatureVector, int64) {
	t.Helper()
	raw, err := os.ReadFile(signatureVectorPath)
	if err != nil {
		t.Fatal(err)
	}
	var vector signatureVector
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&vector); err != nil {
		t.Fatalf("%s: %v", signatureVectorPath, err)
	}
	signedAt, err := strconv.ParseInt(vector.Headers["webhook-timestamp"], 10, 64)
	if err != nil || len(vector.Headers) != 3 {
		t.Fatalf("%s: headers %v want webhook-id, webhook-timestamp and webhook-signature", signatureVectorPath,
			vector.Headers)
	}
	return vector, signedAt
}

// The docs publish this vector; the real signer must still produce it byte for byte.
func TestTheSignatureVectorComesFromTheSigner(t *testing.T) {
	vector, signedAt := loadSignatureVector(t)
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}
	endpoint := uuid.MustParse("0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f")
	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(vector.Body), &event); err != nil {
		t.Fatalf("the vector's body is not JSON: %v", err)
	}
	id, _ := event["id"].(string)
	if id == "" || vector.Headers["webhook-id"] != id {
		t.Fatalf("webhook-id %q, want the event's id %q", vector.Headers["webhook-id"], id)
	}
	signature, err := signer.Sign(endpoint, 1, uuid.MustParse(id), time.Unix(signedAt, 0), []byte(vector.Body))
	if err != nil {
		t.Fatal(err)
	}
	if secret != vector.Secret || signature != vector.Headers["webhook-signature"] {
		t.Fatalf("the vector drifted from the signer:\nsecret %s\nwebhook-signature %s", secret, signature)
	}
	if skew := vector.Now - signedAt; skew <= 0 || skew > 300 {
		t.Fatalf("now is %d s after webhook-timestamp, want inside (0, 300]", skew)
	}

	catalog := loadCatalog(t)
	eventType, _ := event["type"].(string)
	schema := catalog.WebhookSchema(eventType)
	if schema == nil {
		t.Fatalf("the vector's body is a %q event, which the catalog does not document", eventType)
	}
	for _, problem := range catalog.Validate(event, schema, "$") {
		t.Errorf("the vector's body breaks %s: %s", testutil.WebhookCatalogPath, problem)
	}
}

func TestTheGoSnippetVerifiesTheVector(t *testing.T) {
	vector, signedAt := loadSignatureVector(t)
	body, headers := []byte(vector.Body), vector.header()
	now := time.Unix(vector.Now, 0)
	at := func(seconds int64) time.Time { return time.Unix(seconds, 0) }

	if err := verifyFiatlessSignature(vector.Secret, headers, body, now); err != nil {
		t.Fatalf("the vector was refused: %v", err)
	}
	for _, edge := range []int64{signedAt + 300, signedAt - 300} {
		if err := verifyFiatlessSignature(vector.Secret, headers, body, at(edge)); err != nil {
			t.Errorf("the tolerance's edge %d was refused: %v", edge, err)
		}
	}
	rotating := headers.Clone()
	rotating.Set("webhook-signature", "v1,c2lnbmVkIHdpdGggdGhlIG9sZCBzZWNyZXQ= "+headers.Get("webhook-signature"))
	if err := verifyFiatlessSignature(vector.Secret, rotating, body, now); err != nil {
		t.Errorf("a list with an entry of another secret was refused: %v", err)
	}

	changed := append(append([]byte(nil), body...), ' ')
	with := func(name, value string) http.Header {
		edited := headers.Clone()
		if value == "" {
			edited.Del(name)
		} else {
			edited.Set(name, value)
		}
		return edited
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(vector.Secret, "whsec_"))
	if err != nil || len(key) != sha256.Size {
		t.Fatalf("the refusal fixtures are not what they claim (decoded %d bytes, err %v)", len(key), err)
	}
	// The scheme before Standard Webhooks: the whole whsec_ string as the key and a hex MAC.
	old := hmac.New(sha256.New, []byte(vector.Secret))
	old.Write([]byte(vector.Headers["webhook-timestamp"] + ".300."))
	old.Write(body)
	for name, tc := range map[string]struct {
		headers http.Header
		body    []byte
		now     time.Time
		want    string
	}{
		"a changed body":                {headers, changed, now, "signature mismatch"},
		"a changed body, checked first": {headers, changed, at(signedAt + 301), "signature mismatch"},
		"another id":                    {with("webhook-id", uuid.NewString()), body, now, "signature mismatch"},
		"a moved timestamp":             {with("webhook-timestamp", strconv.FormatInt(signedAt+1, 10)), body, now, "signature mismatch"},
		"a stale time":                  {headers, body, at(signedAt + 301), "signature expired"},
		"a time before the window":      {headers, body, at(signedAt - 301), "signature expired"},
		"a v2 entry":                    {with("webhook-signature", "v2,"+strings.TrimPrefix(vector.Headers["webhook-signature"], "v1,")), body, now, "signature mismatch"},
		"the old scheme's MAC":          {with("webhook-signature", "v1,"+hex.EncodeToString(old.Sum(nil))), body, now, "signature mismatch"},
		"no webhook-id":                 {with("webhook-id", ""), body, now, "malformed signature"},
		"no webhook-timestamp":          {with("webhook-timestamp", ""), body, now, "malformed signature"},
		"no webhook-signature":          {with("webhook-signature", ""), body, now, "malformed signature"},
	} {
		if err := verifyFiatlessSignature(vector.Secret, tc.headers, tc.body, tc.now); err == nil || err.Error() != tc.want {
			t.Errorf("%s: error = %v, want %q", name, err, tc.want)
		}
	}
}

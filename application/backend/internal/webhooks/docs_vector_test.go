package webhooks_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"
)

// #region verify
// verifyFiatlessSignature returns nil only for a request the install signed.
// secret is the whole "whsec_…" string; body is the raw request bytes, before any parsing.
func verifyFiatlessSignature(secret, header string, body []byte, now time.Time) error {
	fields := map[string]string{}
	for _, part := range strings.Split(header, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[key] = value
	}
	t, w := fields["t"], fields["w"]
	signedAt, errT := strconv.ParseUint(t, 10, 63)
	window, errW := strconv.ParseUint(w, 10, 63)
	mac, errV := hex.DecodeString(fields["v1"])
	if errT != nil || errW != nil || window == 0 || errV != nil || len(mac) != sha256.Size {
		return errors.New("malformed signature")
	}
	expected := hmac.New(sha256.New, []byte(secret))
	expected.Write([]byte(t + "." + w + "."))
	expected.Write(body)
	if !hmac.Equal(expected.Sum(nil), mac) {
		return errors.New("signature mismatch")
	}
	if skew := now.Unix() - int64(signedAt); skew > int64(window) || -skew > int64(window) {
		return errors.New("signature expired")
	}
	return nil
}

// #endregion verify

const signatureVectorPath = "../../api/webhook-signature-vector.json"

type signatureVector struct {
	Secret string `json:"secret"`
	Header string `json:"header"`
	Body   string `json:"body"`
	Now    int64  `json:"now"`
}

func loadSignatureVector(t *testing.T) (signatureVector, int64, int64) {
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
	var signedAt, window int64
	for _, part := range strings.Split(vector.Header, ",") {
		key, value, _ := strings.Cut(part, "=")
		number, _ := strconv.ParseInt(value, 10, 64)
		switch key {
		case "t":
			signedAt = number
		case "w":
			window = number
		}
	}
	if signedAt == 0 || window == 0 {
		t.Fatalf("%s: header %q has no t and w", signatureVectorPath, vector.Header)
	}
	return vector, signedAt, window
}

// The docs publish this vector; the real signer must still produce it byte for byte.
func TestTheSignatureVectorComesFromTheSigner(t *testing.T) {
	vector, signedAt, window := loadSignatureVector(t)
	signer, err := webhooks.NewSigner(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}
	endpoint := uuid.MustParse("0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f")
	secret, err := signer.EndpointSecret(endpoint, 1)
	if err != nil {
		t.Fatal(err)
	}
	header, err := signer.Sign(endpoint, 1, time.Unix(signedAt, 0), []byte(vector.Body))
	if err != nil {
		t.Fatal(err)
	}
	if secret != vector.Secret || header != vector.Header {
		t.Fatalf("the vector drifted from the signer:\nsecret %s\nheader %s", secret, header)
	}
	if skew := vector.Now - signedAt; skew <= 0 || skew > window {
		t.Fatalf("now is %d s after t, want inside (0, %d]", skew, window)
	}

	catalog := loadCatalog(t)
	var event map[string]any
	if err := json.Unmarshal([]byte(vector.Body), &event); err != nil {
		t.Fatalf("the vector's body is not JSON: %v", err)
	}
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
	vector, signedAt, window := loadSignatureVector(t)
	body := []byte(vector.Body)
	now := time.Unix(vector.Now, 0)
	at := func(seconds int64) time.Time { return time.Unix(seconds, 0) }

	if err := verifyFiatlessSignature(vector.Secret, vector.Header, body, now); err != nil {
		t.Fatalf("the vector was refused: %v", err)
	}
	for _, edge := range []int64{signedAt + window, signedAt - window} {
		if err := verifyFiatlessSignature(vector.Secret, vector.Header, body, at(edge)); err != nil {
			t.Errorf("the window's edge %d was refused: %v", edge, err)
		}
	}
	if err := verifyFiatlessSignature(vector.Secret, vector.Header+",v0=00,x", body, now); err != nil {
		t.Errorf("unknown header keys were not ignored: %v", err)
	}

	changed := append(append([]byte(nil), body...), ' ')
	widened := strings.Replace(vector.Header, "w="+strconv.FormatInt(window, 10), "w="+strconv.FormatInt(window*1000, 10), 1)
	decoded, err := hex.DecodeString(strings.TrimPrefix(vector.Secret, "whsec_"))
	if err != nil || len(decoded) != sha256.Size || widened == vector.Header {
		t.Fatalf("the refusal fixtures are not what they claim (decoded %d bytes, err %v)", len(decoded), err)
	}
	strip := func(key string) string {
		var kept []string
		for _, part := range strings.Split(vector.Header, ",") {
			if !strings.HasPrefix(part, key+"=") {
				kept = append(kept, part)
			}
		}
		return strings.Join(kept, ",")
	}
	for name, tc := range map[string]struct {
		secret, header string
		body           []byte
		now            time.Time
		want           string
	}{
		"a changed body":                {vector.Secret, vector.Header, changed, now, "signature mismatch"},
		"a changed body, checked first": {vector.Secret, vector.Header, changed, at(signedAt + window + 1), "signature mismatch"},
		"a stale time":                  {vector.Secret, vector.Header, body, at(signedAt + window + 1), "signature expired"},
		"a time before the window":      {vector.Secret, vector.Header, body, at(signedAt - window - 1), "signature expired"},
		"a widened window":              {vector.Secret, widened, body, at(signedAt + window + 1), "signature mismatch"},
		"a hex-decoded secret":          {string(decoded), vector.Header, body, now, "signature mismatch"},
		"no t":                          {vector.Secret, strip("t"), body, now, "malformed signature"},
		"no w":                          {vector.Secret, strip("w"), body, now, "malformed signature"},
		"no v1":                         {vector.Secret, strip("v1"), body, now, "malformed signature"},
		"no header":                     {vector.Secret, "", body, now, "malformed signature"},
	} {
		if err := verifyFiatlessSignature(tc.secret, tc.header, tc.body, tc.now); err == nil || err.Error() != tc.want {
			t.Errorf("%s: error = %v, want %q", name, err, tc.want)
		}
	}
}

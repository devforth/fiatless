package apiauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const testProjectID = "00000000-0000-0000-0000-000000000001"

func TestNewVerifierValidation(t *testing.T) {
	digest := digestHex("correct horse battery staple")
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "missing", raw: "", want: "required"},
		{name: "malformed JSON", raw: "[", want: "decode"},
		{name: "trailing JSON", raw: validConfig("one", digest, ScopeLedgerRead) + " []", want: "trailing"},
		{name: "unknown field", raw: fmt.Sprintf(`[{"id":"one","sha256":%q,"scopes":["ledger:read"],"secret":"leak"}]`, digest), want: "unknown field"},
		{name: "empty set", raw: `[]`, want: "at least one"},
		{name: "empty id", raw: validConfig("", digest, ScopeLedgerRead), want: "id is required"},
		{name: "spaced id", raw: validConfig(" one ", digest, ScopeLedgerRead), want: "whitespace"},
		{name: "bad digest", raw: validConfig("one", "xyz", ScopeLedgerRead), want: "64 hexadecimal"},
		{name: "missing project", raw: fmt.Sprintf(`[{"id":"one","sha256":%q,"scopes":["ledger:read"]}]`, digest), want: "project_id"},
		{name: "invalid project", raw: fmt.Sprintf(`[{"id":"one","project_id":"not-a-uuid","sha256":%q,"scopes":["ledger:read"]}]`, digest), want: "project_id"},
		{name: "nil project", raw: fmt.Sprintf(`[{"id":"one","project_id":"00000000-0000-0000-0000-000000000000","sha256":%q,"scopes":["ledger:read"]}]`, digest), want: "project_id"},
		{name: "no scopes", raw: fmt.Sprintf(`[{"id":"one","project_id":%q,"sha256":%q,"scopes":[]}]`, testProjectID, digest), want: "at least one scope"},
		{name: "unknown scope", raw: validConfig("one", digest, Scope("root:*")), want: "unknown scope"},
		{name: "duplicate scope", raw: validConfig("one", digest, ScopeLedgerRead, ScopeLedgerRead), want: "duplicate scope"},
		{name: "duplicate id", raw: `[` + strings.Trim(validConfig("one", digest, ScopeLedgerRead), "[]") + `,` + strings.Trim(validConfig("one", digestHex("two"), ScopeLedgerRead), "[]") + `]`, want: "duplicate id"},
		{name: "duplicate digest", raw: `[` + strings.Trim(validConfig("one", digest, ScopeLedgerRead), "[]") + `,` + strings.Trim(validConfig("two", strings.ToUpper(digest), ScopeWalletsWrite), "[]") + `]`, want: "duplicate SHA-256"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewVerifier(tt.raw)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("NewVerifier() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestVerifierAuthenticatesAndKeepsScopesIsolated(t *testing.T) {
	raw := `[` +
		strings.Trim(validConfig("reader", digestHex("read-secret"), ScopeLedgerRead), "[]") + `,` +
		strings.Trim(validConfig("operator", digestHex("operator-secret"), ScopeWalletsWrite, ScopeAdminSweep), "[]") +
		`]`
	verifier, err := NewVerifier(raw)
	if err != nil {
		t.Fatalf("NewVerifier(): %v", err)
	}

	if _, ok := verifier.Authenticate(""); ok {
		t.Fatal("empty secret authenticated")
	}
	if _, ok := verifier.Authenticate("wrong"); ok {
		t.Fatal("wrong secret authenticated")
	}

	principal, ok := verifier.Authenticate("operator-secret")
	if !ok {
		t.Fatal("valid secret did not authenticate")
	}
	if principal.KeyID() != "operator" {
		t.Fatalf("KeyID() = %q", principal.KeyID())
	}
	if principal.ProjectID() != uuid.MustParse(testProjectID) {
		t.Fatalf("ProjectID() = %s, want %s", principal.ProjectID(), testProjectID)
	}
	if !principal.HasAll(ScopeWalletsWrite, ScopeAdminSweep) {
		t.Fatalf("principal scopes = %v", principal.Scopes())
	}
	if principal.HasAll(ScopeLedgerRead) {
		t.Fatal("ungranted scope was accepted")
	}
	if got, want := principal.Scopes(), []Scope{ScopeAdminSweep, ScopeWalletsWrite}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Scopes() = %v, want %v", got, want)
	}

	copyOfScopes := principal.Scopes()
	copyOfScopes[0] = ScopeAdminChains
	if principal.HasAll(ScopeAdminChains) {
		t.Fatal("Scopes returned mutable principal state")
	}
}

func TestPrincipalContextRoundTrip(t *testing.T) {
	principal := Principal{keyID: "client", projectID: uuid.MustParse(testProjectID), scopes: map[Scope]struct{}{ScopeLedgerRead: {}}}
	ctx := WithPrincipal(context.Background(), principal)
	got, ok := PrincipalFromContext(ctx)
	if !ok || got.KeyID() != "client" || got.ProjectID() != uuid.MustParse(testProjectID) || !got.HasAll(ScopeLedgerRead) {
		t.Fatalf("PrincipalFromContext() = %#v, %v", got, ok)
	}
	if _, ok := PrincipalFromContext(context.Background()); ok {
		t.Fatal("unexpected principal in empty context")
	}
}

func validConfig(id, digest string, scopes ...Scope) string {
	quotedScopes := make([]string, len(scopes))
	for i, scope := range scopes {
		quotedScopes[i] = fmt.Sprintf("%q", scope)
	}
	return fmt.Sprintf(`[{"id":%q,"project_id":%q,"sha256":%q,"scopes":[%s]}]`, id, testProjectID, digest, strings.Join(quotedScopes, ","))
}

func digestHex(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:])
}

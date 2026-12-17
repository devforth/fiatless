package apiauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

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
		{name: "no scopes", raw: fmt.Sprintf(`[{"id":"one","sha256":%q,"scopes":[]}]`, digest), want: "at least one scope"},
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

func TestAKeyIDTakesAtMost128Bytes(t *testing.T) {
	for length, accepted := range map[int]bool{128: true, 129: false} {
		_, err := NewVerifier(validConfig(strings.Repeat("a", length), digestHex("one"), ScopeLedgerRead))
		if (err == nil) != accepted || err != nil && !strings.Contains(err.Error(), "at most 128 bytes") {
			t.Errorf("an id of %d bytes: %v, want accepted %t", length, err, accepted)
		}
	}
}

// An env file keeps the quotes a shell strips: a quoted key set is refused naming them, any other malformed one is not.
func TestAQuotedKeySetIsRefusedNamingTheQuotes(t *testing.T) {
	const hint = "write the array bare, since an env file keeps the quotes a shell strips"
	array := validConfig("one", digestHex("one"), ScopeLedgerRead)
	for raw, quoted := range map[string]bool{
		"'" + array + "'": true, `"` + array + `"`: true, " \t'" + array + "'\n": true,
		"[": false, `{"id":"one"}`: false, array + "'": false,
	} {
		_, err := NewVerifier(raw)
		if err == nil || strings.Contains(err.Error(), hint) != quoted {
			t.Errorf("NewVerifier(%q) = %v, want the quotes named: %t", raw, err, quoted)
		}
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
	principal := Principal{keyID: "client", scopes: map[Scope]struct{}{ScopeLedgerRead: {}}}
	ctx := WithPrincipal(context.Background(), principal)
	got, ok := PrincipalFromContext(ctx)
	if !ok || got.KeyID() != "client" || !got.HasAll(ScopeLedgerRead) {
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
	return fmt.Sprintf(`[{"id":%q,"sha256":%q,"scopes":[%s]}]`, id, digest, strings.Join(quotedScopes, ","))
}

func digestHex(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:])
}

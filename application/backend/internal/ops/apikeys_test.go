package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/apiauth"
)

// newAPIKey issues a durable credential through the real operator action and
// returns its result. Nothing here inserts an api_keys row directly: a row this
// package did not write proves nothing about whether the command can write one.
func newAPIKey(t *testing.T, db *gorm.DB, request CreateAPIKeyRequest) CreateAPIKeyResult {
	t.Helper()
	if request.ProjectID == uuid.Nil {
		request.ProjectID = uuid.New()
	}
	if request.ProjectName == "" {
		request.ProjectName = "Acceptance Tenant"
	}
	if request.Name == "" {
		request.Name = "integration " + uuid.NewString()[:8]
	}
	if len(request.Scopes) == 0 {
		request.Scopes = []apiauth.Scope{apiauth.ScopeLedgerRead}
	}
	if request.Operator == "" {
		request.Operator = "operator@example.test"
	}
	if request.Reason == "" {
		request.Reason = "acceptance"
	}
	result, err := CreateAPIKey(context.Background(), db, request)
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	return result
}

// auditActions returns every audit action recorded against one target, oldest
// first.
func auditActions(t *testing.T, db *gorm.DB, targetID string) []string {
	t.Helper()
	var rows []struct {
		Action    string `gorm:"column:action"`
		ActorID   string `gorm:"column:actor_id"`
		ActorType string `gorm:"column:actor_type"`
	}
	if err := db.Raw(`
		SELECT action, actor_id, actor_type FROM audit_events
		 WHERE target_id = ? ORDER BY occurred_at, id
	`, targetID).Scan(&rows).Error; err != nil {
		t.Fatalf("read audit events: %v", err)
	}
	actions := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.ActorType != "admin_user" || strings.TrimSpace(row.ActorID) == "" {
			t.Fatalf("audit row %+v does not name an accountable operator", row)
		}
		actions = append(actions, row.Action)
	}
	return actions
}

// TestRevokingADurableKeyTakesEffectWithoutARestart.
//
// This is the audit finding, stated as a test. ONE authority is built, before
// the revocation, and it is never rebuilt — so a pass means the running process
// stopped honouring the credential, not that a restart re-read a config file.
func TestRevokingADurableKeyTakesEffectWithoutARestart(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	created := newAPIKey(t, db, CreateAPIKeyRequest{
		Scopes: []apiauth.Scope{apiauth.ScopeLedgerRead, apiauth.ScopeWithdrawalsWrite},
	})

	// Built once. Nothing below reconstructs it.
	authority := apiauth.NewAuthority(nil, db)

	principal, err := authority.Authenticate(ctx, created.Secret)
	if err != nil {
		t.Fatalf("durable key did not authenticate: %v", err)
	}
	if principal.KeyID() != created.KeyID.String() {
		t.Fatalf("principal key = %q, want %q", principal.KeyID(), created.KeyID)
	}
	if principal.ProjectID() != created.ProjectID {
		t.Fatalf("principal project = %s, want %s", principal.ProjectID(), created.ProjectID)
	}
	if !principal.HasAll(apiauth.ScopeLedgerRead, apiauth.ScopeWithdrawalsWrite) {
		t.Fatalf("principal scopes = %v", principal.Scopes())
	}
	if principal.HasAll(apiauth.ScopeAdminSweep) {
		t.Fatal("principal carries a scope the key was never granted")
	}

	revoked, err := RevokeAPIKey(ctx, db, RevokeAPIKeyRequest{
		KeyID: created.KeyID, Operator: "responder@example.test", Reason: "leaked in a support ticket",
	})
	if err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if revoked.RevokedAt.IsZero() {
		t.Fatal("revocation reported no timestamp")
	}

	if _, err := authority.Authenticate(ctx, created.Secret); !errors.Is(err, apiauth.ErrCredentialRevoked) {
		t.Fatalf("revoked key authenticated: err = %v", err)
	}

	if got := auditActions(t, db, created.KeyID.String()); len(got) != 2 ||
		got[0] != "api_key.create" || got[1] != "api_key.revoke" {
		t.Fatalf("audit trail = %v, want [api_key.create api_key.revoke]", got)
	}
}

// TestExpiredDurableKeyIsRefused proves expiry is enforced by the database
// clock at authentication time, not only recorded.
func TestExpiredDurableKeyIsRefused(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	created := newAPIKey(t, db, CreateAPIKeyRequest{ExpiresIn: 1500 * time.Millisecond})
	if created.ExpiresAt == nil {
		t.Fatal("created key recorded no expiry")
	}

	authority := apiauth.NewAuthority(nil, db)
	if _, err := authority.Authenticate(ctx, created.Secret); err != nil {
		t.Fatalf("key was refused before its expiry: %v", err)
	}

	// Wait on the database's own clock rather than this process's: the column
	// is written from CURRENT_TIMESTAMP and compared to clock_timestamp().
	deadline := time.Now().Add(15 * time.Second)
	for {
		var expired []bool
		if err := db.Raw(`SELECT expires_at <= clock_timestamp() FROM api_keys WHERE id = ?`,
			created.KeyID).Scan(&expired).Error; err != nil {
			t.Fatalf("read expiry state: %v", err)
		}
		if len(expired) == 1 && expired[0] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("key never reached its expiry")
		}
		time.Sleep(100 * time.Millisecond)
	}

	if _, err := authority.Authenticate(ctx, created.Secret); !errors.Is(err, apiauth.ErrCredentialExpired) {
		t.Fatalf("expired key authenticated: err = %v", err)
	}
}

// TestAdoptedBootstrapDigestBecomesRevocable.
//
// The migration path, end to end. A deployment running on API_AUTH_KEYS_JSON
// alone keeps authenticating; adopting the digest makes the same credential
// durable without re-issuing it; revoking it then stops it even though the
// environment variable still lists it. That last step is the one that fails if
// the authority ever falls back to the bootstrap set after a durable refusal.
func TestAdoptedBootstrapDigestBecomesRevocable(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()

	secret := "bootstrap-secret-value"
	digest := sha256.Sum256([]byte(secret))
	projectID := uuid.New()
	bootstrap, err := apiauth.NewVerifier(fmt.Sprintf(
		`[{"id":"env-key","project_id":%q,"sha256":%q,"scopes":["ledger:read"]}]`,
		projectID, hex.EncodeToString(digest[:])))
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	authority := apiauth.NewAuthority(bootstrap, db)

	principal, err := authority.Authenticate(ctx, secret)
	if err != nil {
		t.Fatalf("bootstrap key stopped working after the upgrade: %v", err)
	}
	if principal.KeyID() != "env-key" {
		t.Fatalf("bootstrap principal key = %q", principal.KeyID())
	}
	if perKey, perProject := principal.RateLimits(); perKey != apiauth.DefaultKeyRequestsPerMinute ||
		perProject != apiauth.DefaultProjectRequestsPerMinute {
		t.Fatalf("bootstrap limits = %d/%d, want the package defaults", perKey, perProject)
	}

	adopted := newAPIKey(t, db, CreateAPIKeyRequest{
		ProjectID:       projectID,
		SHA256Digest:    hex.EncodeToString(digest[:]),
		RateLimitPerMin: 5,
	})
	if !adopted.Adopted || adopted.Secret != "" {
		t.Fatalf("adoption issued a secret: %+v", adopted)
	}

	principal, err = authority.Authenticate(ctx, secret)
	if err != nil {
		t.Fatalf("adopted key did not authenticate: %v", err)
	}
	if principal.KeyID() != adopted.KeyID.String() {
		t.Fatalf("adopted digest still resolved from the environment: key = %q", principal.KeyID())
	}
	if perKey, _ := principal.RateLimits(); perKey != 5 {
		t.Fatalf("adopted key limit = %d, want 5", perKey)
	}

	if _, err := RevokeAPIKey(ctx, db, RevokeAPIKeyRequest{
		KeyID: adopted.KeyID, Operator: "responder@example.test", Reason: "rotating the bootstrap key",
	}); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, err := authority.Authenticate(ctx, secret); !errors.Is(err, apiauth.ErrCredentialRevoked) {
		t.Fatalf("revoked credential fell back to API_AUTH_KEYS_JSON: err = %v", err)
	}

	// Adopting the same digest twice would create two rows for one credential,
	// and revoking either would leave it alive.
	if _, err := CreateAPIKey(ctx, db, CreateAPIKeyRequest{
		ProjectID: projectID, ProjectName: "x", Name: "duplicate",
		Scopes:       []apiauth.Scope{apiauth.ScopeLedgerRead},
		SHA256Digest: hex.EncodeToString(digest[:]),
		Operator:     "operator@example.test", Reason: "duplicate",
	}); !errors.Is(err, ErrAPIKeyDigestExists) {
		t.Fatalf("duplicate adoption was accepted: err = %v", err)
	}
}

// TestAnUnreadableAuthorityFailsClosed.
//
// A database that cannot answer "is this key revoked?" has not answered "no".
// Falling back to API_AUTH_KEYS_JSON on a lookup failure would turn every
// database blip into a window in which revoked credentials work again — and
// the blip is exactly when an attacker's key is most likely to be the one being
// presented. The bootstrap set below DOES hold this secret, so a pass means the
// fallback was skipped deliberately rather than for want of a match.
func TestAnUnreadableAuthorityFailsClosed(t *testing.T) {
	db := testutilDB(t)
	secret := "fail-closed-secret"
	digest := sha256.Sum256([]byte(secret))
	bootstrap, err := apiauth.NewVerifier(fmt.Sprintf(
		`[{"id":"env-key","project_id":%q,"sha256":%q,"scopes":["ledger:read"]}]`,
		uuid.New(), hex.EncodeToString(digest[:])))
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	authority := apiauth.NewAuthority(bootstrap, db)

	if _, err := authority.Authenticate(context.Background(), secret); err != nil {
		t.Fatalf("the bootstrap secret does not authenticate at all: %v", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = authority.Authenticate(cancelled, secret)
	if err == nil {
		t.Fatal("an unreadable authority authenticated from the environment variable")
	}
	if errors.Is(err, apiauth.ErrCredentialUnknown) {
		t.Fatalf("an infrastructure failure was reported as an unknown credential: %v", err)
	}
}

// TestRotateAPIKeyReplacesTheCredentialInOneTransaction.
func TestRotateAPIKeyReplacesTheCredentialInOneTransaction(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	created := newAPIKey(t, db, CreateAPIKeyRequest{
		Scopes:          []apiauth.Scope{apiauth.ScopeLedgerRead, apiauth.ScopeWebhooksManage},
		ExpiresIn:       48 * time.Hour,
		RateLimitPerMin: 42,
	})
	authority := apiauth.NewAuthority(nil, db)

	rotated, err := RotateAPIKey(ctx, db, RotateAPIKeyRequest{
		KeyID: created.KeyID, Operator: "operator@example.test", Reason: "quarterly rotation",
	})
	if err != nil {
		t.Fatalf("RotateAPIKey: %v", err)
	}
	if rotated.Created.Secret == "" || rotated.Created.Secret == created.Secret {
		t.Fatal("rotation did not issue a new secret")
	}

	if _, err := authority.Authenticate(ctx, created.Secret); !errors.Is(err, apiauth.ErrCredentialRevoked) {
		t.Fatalf("the rotated-away credential still authenticates: err = %v", err)
	}
	principal, err := authority.Authenticate(ctx, rotated.Created.Secret)
	if err != nil {
		t.Fatalf("replacement did not authenticate: %v", err)
	}
	if !principal.HasAll(apiauth.ScopeLedgerRead, apiauth.ScopeWebhooksManage) {
		t.Fatalf("replacement scopes = %v, want the original grant", principal.Scopes())
	}
	if principal.ProjectID() != created.ProjectID {
		t.Fatalf("replacement project = %s, want %s", principal.ProjectID(), created.ProjectID)
	}
	if perKey, _ := principal.RateLimits(); perKey != 42 {
		t.Fatalf("replacement rate limit = %d, want the original 42", perKey)
	}
	// An inherited lifetime, not a dropped one: rotation must never quietly
	// turn an expiring credential into a permanent one.
	if rotated.Created.ExpiresAt == nil {
		t.Fatal("replacement inherited no expiry from an expiring key")
	}

	if got := auditActions(t, db, rotated.Created.KeyID.String()); len(got) != 1 || got[0] != "api_key.create" {
		t.Fatalf("replacement audit trail = %v", got)
	}
	if got := auditActions(t, db, created.KeyID.String()); len(got) != 2 ||
		got[1] != "api_key.revoke" {
		t.Fatalf("original audit trail = %v", got)
	}

	if _, err := RotateAPIKey(ctx, db, RotateAPIKeyRequest{
		KeyID: created.KeyID, Operator: "operator@example.test", Reason: "again",
	}); !errors.Is(err, ErrAPIKeyAlreadyRevoked) {
		t.Fatalf("a revoked key was rotated again: err = %v", err)
	}
}

// TestRevokeRefusesUnknownAndRepeatedRevocations. A second revocation must not
// overwrite the first operator's name and reason, and revoking a key that does
// not exist must not read as success.
func TestRevokeRefusesUnknownAndRepeatedRevocations(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	created := newAPIKey(t, db, CreateAPIKeyRequest{})

	if _, err := RevokeAPIKey(ctx, db, RevokeAPIKeyRequest{
		KeyID: uuid.New(), Operator: "operator@example.test", Reason: "typo",
	}); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("revoking an unknown key: err = %v", err)
	}

	if _, err := RevokeAPIKey(ctx, db, RevokeAPIKeyRequest{
		KeyID: created.KeyID, Operator: "first@example.test", Reason: "the real incident",
	}); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, err := RevokeAPIKey(ctx, db, RevokeAPIKeyRequest{
		KeyID: created.KeyID, Operator: "second@example.test", Reason: "duplicate",
	}); !errors.Is(err, ErrAPIKeyAlreadyRevoked) {
		t.Fatalf("second revocation: err = %v", err)
	}

	var stored struct {
		RevokedBy string `gorm:"column:revoked_by"`
		Reason    string `gorm:"column:revocation_reason"`
	}
	if err := db.Raw(`SELECT revoked_by, revocation_reason FROM api_keys WHERE id = ?`,
		created.KeyID).Scan(&stored).Error; err != nil {
		t.Fatalf("read revocation: %v", err)
	}
	if stored.RevokedBy != "first@example.test" || stored.Reason != "the real incident" {
		t.Fatalf("the second revocation overwrote the first: %+v", stored)
	}
}

// TestSetAPIRateLimitIsDurableAndAudited covers both subjects, because a
// command that only ever moves the key's ceiling leaves the project's ceiling
// as another column with no writer.
func TestSetAPIRateLimitIsDurableAndAudited(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	created := newAPIKey(t, db, CreateAPIKeyRequest{RateLimitPerMin: 100})

	keyChange, err := SetAPIRateLimit(ctx, db, SetAPIRateLimitRequest{
		KeyID: created.KeyID, RequestsPerMin: 7,
		Operator: "operator@example.test", Reason: "noisy client",
	})
	if err != nil {
		t.Fatalf("SetAPIRateLimit(key): %v", err)
	}
	if keyChange.Previous != 100 || keyChange.Current != 7 {
		t.Fatalf("key change = %+v", keyChange)
	}
	projectChange, err := SetAPIRateLimit(ctx, db, SetAPIRateLimitRequest{
		ProjectID: created.ProjectID, RequestsPerMin: 9,
		Operator: "operator@example.test", Reason: "tenant ceiling",
	})
	if err != nil {
		t.Fatalf("SetAPIRateLimit(project): %v", err)
	}
	if projectChange.Previous != apiauth.DefaultProjectRequestsPerMinute || projectChange.Current != 9 {
		t.Fatalf("project change = %+v", projectChange)
	}

	principal, err := apiauth.NewAuthority(nil, db).Authenticate(ctx, created.Secret)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	perKey, perProject := principal.RateLimits()
	if perKey != 7 || perProject != 9 {
		t.Fatalf("runtime limits = %d/%d, want 7/9", perKey, perProject)
	}

	if got := auditActions(t, db, created.KeyID.String()); len(got) != 2 || got[1] != "api_key.rate_limit" {
		t.Fatalf("key audit trail = %v", got)
	}
	if got := auditActions(t, db, created.ProjectID.String()); len(got) != 1 || got[0] != "project.rate_limit" {
		t.Fatalf("project audit trail = %v", got)
	}

	if _, err := SetAPIRateLimit(ctx, db, SetAPIRateLimitRequest{
		KeyID: created.KeyID, ProjectID: created.ProjectID, RequestsPerMin: 5,
		Operator: "operator@example.test", Reason: "ambiguous",
	}); err == nil {
		t.Fatal("naming both a key and a project was accepted")
	}
}

// TestCreateAPIKeyRefusesAnUnknownScope. A stored scope this build does not
// implement is a grant nobody can reason about; it must be refused at the
// terminal, not stored and silently ignored.
func TestCreateAPIKeyRefusesAnUnknownScope(t *testing.T) {
	db := testutilDB(t)
	_, err := CreateAPIKey(context.Background(), db, CreateAPIKeyRequest{
		ProjectID: uuid.New(), ProjectName: "tenant", Name: "bad",
		Scopes:   []apiauth.Scope{apiauth.ScopeLedgerRead, "ledger:write"},
		Operator: "operator@example.test", Reason: "typo",
	})
	if err == nil || !strings.Contains(err.Error(), "ledger:write") {
		t.Fatalf("unknown scope was accepted: err = %v", err)
	}
}

// TestListAPIKeysReportsTheStatusAnOperatorActsOn.
func TestListAPIKeysReportsTheStatusAnOperatorActsOn(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	live := newAPIKey(t, db, CreateAPIKeyRequest{})
	dead := newAPIKey(t, db, CreateAPIKeyRequest{ProjectID: live.ProjectID})
	if _, err := RevokeAPIKey(ctx, db, RevokeAPIKeyRequest{
		KeyID: dead.KeyID, Operator: "responder@example.test", Reason: "compromised",
	}); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}

	rows, err := ListAPIKeys(ctx, db, live.ProjectID)
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	status := map[string]string{}
	for _, row := range rows {
		status[row.ID] = row.Status
	}
	if status[live.KeyID.String()] != "active" || status[dead.KeyID.String()] != "revoked" {
		t.Fatalf("statuses = %v", status)
	}

	// Scoping by project must actually scope: a listing that ignores its filter
	// shows an operator another tenant's credentials.
	other := newAPIKey(t, db, CreateAPIKeyRequest{})
	rows, err = ListAPIKeys(ctx, db, live.ProjectID)
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	for _, row := range rows {
		if row.ID == other.KeyID.String() {
			t.Fatal("the project filter returned another tenant's key")
		}
	}
	if rows, err = ListAPIKeys(ctx, db, uuid.Nil); err != nil || len(rows) != 3 {
		t.Fatalf("unfiltered listing returned %d rows, err = %v", len(rows), err)
	}
}

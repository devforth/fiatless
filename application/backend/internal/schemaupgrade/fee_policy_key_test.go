package schemaupgrade

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/testutil"
)

// The migrations that grant one door's key to the seeded operator, by their slug.
var operatorKeyGrants = map[string]string{
	"custom:fee_policy.configure": "_an_evm_network_pays_within_fee_limits_set_in_the_console.",
	"custom:coins.price_sources":  "_the_seeded_operator_edits_a_coins_price_sources.",
}

// The role statement alone: the migration's table needs the schema it creates, and this test applies the grant twice.
func operatorKeyGrant(t *testing.T, slug string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+slug+"up.sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the %s migration: %v %v", slug, matches, err)
	}
	up := migrationText(t, filepath.Base(matches[0]))
	start := strings.Index(up, "UPDATE public.admin_roles")
	end := strings.LastIndex(up, "COMMIT;")
	if start < 0 || end < start {
		t.Fatalf("the %s migration grants no role", slug)
	}
	return up[start:end]
}

// A door's key goes to the seeded operator of an existing install that nobody saved; the merchant and the observer
// get nothing, and an empty role is the console's to fill.
func TestTheFeePolicyKeyReachesOnlyTheSeededOperatorNobodySaved(t *testing.T) {
	permissions, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "permissions.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for key, slug := range operatorKeyGrants {
		t.Run(key, func(t *testing.T) { operatorKeyReachesOnlyTheSeededOperator(t, permissions, key, slug) })
	}
}

func operatorKeyReachesOnlyTheSeededOperator(t *testing.T, permissions []byte, key, slug string) {
	if !regexp.MustCompile(`door: "` + regexp.QuoteMeta(strings.TrimPrefix(key, "custom:")) + `"`).Match(permissions) {
		t.Fatalf("permissions.ts declares no door for %s", key)
	}
	grant := operatorKeyGrant(t, slug)
	if !strings.Contains(grant, `'["`+key+`"]'`) {
		t.Fatalf("the migration does not grant %s", key)
	}
	sorted := func(keys ...string) string {
		slices.Sort(keys)
		return `["` + strings.Join(keys, `", "`) + `"]`
	}

	type role struct{ name, label, permissions string }
	for _, c := range []struct {
		what   string
		roles  []role
		audits [][2]string
		want   map[string]string
	}{{
		what: "the seeded operator nobody saved takes the key, sorted among its grants; the others do not",
		roles: []role{
			{"operator", "Operator", `["withdrawals:list", "custom:sweeps.run", "custom:blockchains.configure"]`},
			{"merchant", "Merchant", `["withdrawals:list", "custom:withdrawals.create"]`},
			{"observer", "Observer", `["withdrawals:list"]`},
		},
		audits: [][2]string{{"admin_console.admin_roles.seed", "operator"}, {"admin_console.admin_roles.edit", "observer"}},
		want: map[string]string{
			"operator": sorted("custom:blockchains.configure", key, "custom:sweeps.run", "withdrawals:list"),
			"merchant": `["withdrawals:list", "custom:withdrawals.create"]`,
			"observer": `["withdrawals:list"]`,
		},
	}, {
		what:   "an operator an administrator saved is left as it is",
		roles:  []role{{"operator", "Operator", `["withdrawals:list"]`}},
		audits: [][2]string{{"admin_console.admin_roles.edit", "operator"}},
		want:   map[string]string{"operator": `["withdrawals:list"]`},
	}, {
		what:  "an empty operator stays empty for the console to fill",
		roles: []role{{"operator", "Operator", `[]`}},
		want:  map[string]string{"operator": `[]`},
	}} {
		t.Run(c.what, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			for _, r := range c.roles {
				mustExec(t, db, `INSERT INTO admin_roles (name, label, permissions) VALUES (?, ?, ?::jsonb)`,
					r.name, r.label, r.permissions)
			}
			for _, audit := range c.audits {
				mustExec(t, db, `
					INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
					VALUES (?, 'admin_user', 'owner@example.com', ?, 'admin_role', ?, '{}', now())`,
					uuid.New(), audit[0], audit[1])
			}
			// Twice: an upgrade that reruns finds nothing more to grant.
			for range 2 {
				if err := db.Exec(grant).Error; err != nil {
					t.Fatalf("apply the grant: %v", err)
				}
			}
			for name, want := range c.want {
				if got := rolePermissions(t, db, name); got != want {
					t.Errorf("%s holds %s, want %s", name, got, want)
				}
			}
			if got := rolePermissions(t, db, "security_admin"); got != `["*"]` {
				t.Errorf("security_admin holds %s, want [\"*\"]", got)
			}
		})
	}
}

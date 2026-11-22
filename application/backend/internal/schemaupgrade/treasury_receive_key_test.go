package schemaupgrade

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const receiveKeySlug = "_the_seeded_operator_and_merchant_may_top_up_the_treasury."

// Found by slug, so a renumbering at merge cannot orphan the test.
func receiveKeyGrant(t *testing.T) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+receiveKeySlug+"up.sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the receive key migration: %v %v", matches, err)
	}
	up := strings.TrimSpace(migrationText(t, filepath.Base(matches[0])))
	return strings.TrimSuffix(strings.TrimPrefix(up, "BEGIN;"), "COMMIT;")
}

// Owner 2026-11-21: custom:treasury.receive goes to the seeded operator and merchant of an existing install. A role an
// administrator created or saved is theirs; an empty one is the console's to fill; the observer gets nothing.
func TestTheReceiveKeyReachesOnlyTheSeededRolesNobodySaved(t *testing.T) {
	t.Cleanup(startPostgres(t))
	const key = "custom:treasury.receive"

	// The key the migration grants is one the console checks: a typo would make every later save of the role refuse.
	permissions, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "permissions.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`door: "` + regexp.QuoteMeta(strings.TrimPrefix(key, "custom:")) + `"`).Match(permissions) {
		t.Fatalf("permissions.ts declares no door for %s", key)
	}
	if !strings.Contains(receiveKeyGrant(t), `'["`+key+`"]'`) {
		t.Fatalf("the migration does not grant %s", key)
	}

	type role struct{ name, label, permissions string }
	cases := []struct {
		what   string
		roles  []role
		audits [][2]string // action, target
		want   map[string]string
	}{{
		what: "a seeded operator and merchant nobody saved take the key, sorted among their grants",
		roles: []role{
			{"operator", "Operator", `["withdrawals:list", "custom:withdrawals.create", "custom:sweeps.run"]`},
			{"merchant", "Merchant", `["withdrawals:list", "custom:withdrawals.create"]`},
			{"observer", "Observer", `["withdrawals:list"]`},
		},
		// The console's own seeding, and an edit of another role, are no administrator's save of these.
		audits: [][2]string{
			{"admin_console.admin_roles.seed", "operator"}, {"admin_console.admin_roles.seed", "merchant"},
			{"admin_console.admin_roles.edit", "observer"}, {"admin_console.admin_roles.edit", "somebody_else"},
		},
		want: map[string]string{
			"operator": `["custom:sweeps.run", "custom:treasury.receive", "custom:withdrawals.create", "withdrawals:list"]`,
			"merchant": `["custom:treasury.receive", "custom:withdrawals.create", "withdrawals:list"]`,
			"observer": `["withdrawals:list"]`,
		},
	}, {
		what: "roles an administrator saved or created are left as they are",
		roles: []role{
			{"operator", "Operator", `["withdrawals:list"]`},
			{"merchant", "Merchant", `["payments:list"]`},
		},
		audits: [][2]string{{"admin_console.admin_roles.edit", "operator"}, {"admin_console.admin_roles.create", "merchant"}},
		want:   map[string]string{"operator": `["withdrawals:list"]`, "merchant": `["payments:list"]`},
	}, {
		what: "an empty role stays empty for the console to fill, and a held key is not doubled",
		roles: []role{
			{"operator", rolePlaceholderLabel(t), `[]`},
			{"merchant", "Merchant", `["custom:treasury.receive", "payments:list"]`},
		},
		want: map[string]string{"operator": `[]`, "merchant": `["custom:treasury.receive", "payments:list"]`},
	}}
	for _, c := range cases {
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
				if err := db.Exec(receiveKeyGrant(t)).Error; err != nil {
					t.Fatalf("apply the migration: %v", err)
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

func rolePermissions(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var permissions string
	if err := db.Raw(`SELECT permissions::text FROM admin_roles WHERE name = ?`, name).Row().Scan(&permissions); err != nil {
		t.Fatalf("read the %s role: %v", name, err)
	}
	return permissions
}

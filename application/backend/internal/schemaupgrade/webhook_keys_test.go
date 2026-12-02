package schemaupgrade

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/testutil"
)

const webhookKeysSlug = "_the_seeded_roles_see_and_manage_webhooks."

// Found by slug, so a renumbering at merge cannot orphan the test.
func webhookKeysGrant(t *testing.T) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+webhookKeysSlug+"up.sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the webhook keys migration: %v %v", matches, err)
	}
	up := migrationText(t, filepath.Base(matches[0]))
	start := strings.Index(up, "UPDATE public.admin_roles")
	end := strings.LastIndex(up, "COMMIT;")
	if start < 0 || end < start {
		t.Fatal("the webhook keys migration grants no role")
	}
	return up[start:end]
}

// Owner 11-23: webhooks.manage for the seeded operator and merchant of an existing install, and the observer reads the
// pages; a role an administrator saved or created is theirs, an empty one the console's, and security_admin keeps *.
func TestTheWebhookKeysReachOnlyTheSeededRolesNobodySaved(t *testing.T) {
	// The keys the migration grants are ones the console checks: a typo would make every later save of the role refuse.
	permissions, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "permissions.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, door := range []string{"webhooks.read", "webhooks.manage"} {
		if !regexp.MustCompile(`door: "` + regexp.QuoteMeta(door) + `"`).Match(permissions) {
			t.Fatalf("permissions.ts declares no door custom:%s", door)
		}
	}

	type role struct{ name, permissions string }
	cases := []struct {
		what   string
		roles  []role
		audits [][2]string // action, target
		want   map[string]string
	}{{
		what: "the seeded roles nobody saved take their keys, sorted among their grants",
		roles: []role{
			{"operator", `["withdrawals:list", "custom:sweeps.run"]`},
			{"merchant", `["withdrawals:list", "custom:withdrawals.create"]`},
			{"observer", `["withdrawals:list"]`},
		},
		// The console's own seeding, and an edit of another role, are no administrator's save of these.
		audits: [][2]string{
			{"admin_console.admin_roles.seed", "operator"}, {"admin_console.admin_roles.seed", "merchant"},
			{"admin_console.admin_roles.edit", "somebody_else"},
		},
		want: map[string]string{
			"operator": `["custom:sweeps.run", "custom:webhooks.manage", "custom:webhooks.read", "withdrawals:list"]`,
			"merchant": `["custom:webhooks.manage", "custom:webhooks.read", "custom:withdrawals.create", "withdrawals:list"]`,
			"observer": `["custom:webhooks.read", "withdrawals:list"]`,
		},
	}, {
		what:   "roles an administrator saved or created are left as they are",
		roles:  []role{{"operator", `["withdrawals:list"]`}, {"merchant", `["payments:list"]`}, {"observer", `["payments:list"]`}},
		audits: [][2]string{{"admin_console.admin_roles.edit", "operator"}, {"admin_console.admin_roles.create", "merchant"}, {"admin_console.admin_roles.edit", "observer"}},
		want:   map[string]string{"operator": `["withdrawals:list"]`, "merchant": `["payments:list"]`, "observer": `["payments:list"]`},
	}, {
		what:  "an empty role stays empty for the console to fill, and a held key is not doubled",
		roles: []role{{"operator", `[]`}, {"merchant", `["custom:webhooks.read", "payments:list"]`}, {"observer", `["custom:webhooks.read"]`}},
		want: map[string]string{
			"operator": `[]`,
			"merchant": `["custom:webhooks.manage", "custom:webhooks.read", "payments:list"]`,
			"observer": `["custom:webhooks.read"]`,
		},
	}}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			for _, r := range c.roles {
				mustExec(t, db, `INSERT INTO admin_roles (name, label, permissions) VALUES (?, ?, ?::jsonb)`,
					r.name, r.name, r.permissions)
			}
			for _, audit := range c.audits {
				mustExec(t, db, `
					INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
					VALUES (?, 'admin_user', 'owner@example.com', ?, 'admin_role', ?, '{}', now())`,
					uuid.New(), audit[0], audit[1])
			}
			// Twice: an upgrade that reruns finds nothing more to grant.
			for range 2 {
				if err := db.Exec(webhookKeysGrant(t)).Error; err != nil {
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

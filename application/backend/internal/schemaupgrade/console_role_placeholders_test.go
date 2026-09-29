package schemaupgrade

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/testutil"
)

const rolePlaceholderSlug = "_the_console_lists_only_credited_payments_and_retires_role_placeholders."

// Found by slug, so a renumbering at merge cannot orphan the test.
func rolePlaceholderRetirement(t *testing.T) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+rolePlaceholderSlug+"up.sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the role placeholder migration: %v %v", matches, err)
	}
	return filepath.Base(matches[0])
}

// The label migration 19 gave the empty rows it wrote for roles existing accounts held.
func rolePlaceholderLabel(t *testing.T) string {
	t.Helper()
	match := regexp.MustCompile(`account\.role,\s*'([^']+)',\s*'\[\]'::jsonb`).FindStringSubmatch(
		migrationText(t, "19_console_roles_carry_their_own_permissions.up.sql"))
	if match == nil {
		t.Fatal("migration 19 no longer writes a labelled placeholder")
	}
	return match[1]
}

// Lives in Go: the admin image lacks the migrations directory, so a TypeScript test would fail its build.
func TestTheConsoleKnowsTheRolesMigrationsPlaceholderLabel(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "resources", "admin_roles.ts"))
	if err != nil {
		t.Fatalf("read resources/admin_roles.ts: %v", err)
	}
	match := regexp.MustCompile(`SEED_PLACEHOLDER_LABEL =\s*"([^"]+)"`).FindSubmatch(source)
	if match == nil {
		t.Fatal("resources/admin_roles.ts no longer declares SEED_PLACEHOLDER_LABEL as one string literal")
	}
	if got, want := string(match[1]), rolePlaceholderLabel(t); got != want {
		t.Errorf("the console fills rows labelled %q, but migration 19 labelled its placeholders %q", got, want)
	}
}

// A placeholder the console already filled, or one an administrator saved, is not one any more.
func TestAFilledOrSavedRolePlaceholderIsRetired(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	placeholder := rolePlaceholderLabel(t)
	mustExec(t, db, `
		INSERT INTO admin_roles (name, label, permissions) VALUES
			('filled', ?, '["wallets:list"]'), ('emptied', ?, '[]'), ('untouched', ?, '[]')`,
		placeholder, placeholder, placeholder)
	for _, audit := range []struct{ action, target string }{
		{"admin_console.admin_roles.edit", "emptied"},
		// Neither retires untouched: another role's edit, and the console's own seeding attempt.
		{"admin_console.admin_roles.edit", "somebody_else"},
		{"admin_console.admin_roles.seed", "untouched"},
	} {
		mustExec(t, db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.com', ?, 'admin_role', ?, '{}', now())`,
			uuid.New(), audit.action, audit.target)
	}

	up := strings.TrimSpace(migrationText(t, rolePlaceholderRetirement(t)))
	up = strings.TrimSuffix(strings.TrimPrefix(up, "BEGIN;"), "COMMIT;")
	if err := db.Exec(up).Error; err != nil {
		t.Fatalf("apply the migration over the placeholders: %v", err)
	}

	var rows []struct {
		Name        string `gorm:"column:name"`
		Label       string `gorm:"column:label"`
		Permissions string `gorm:"column:permissions"`
	}
	if err := db.Raw(`SELECT name, label, permissions::text AS permissions FROM admin_roles
		WHERE name IN ('filled', 'emptied', 'untouched') ORDER BY name`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("roles = %+v, want the three placeholders", rows)
	}
	for _, row := range rows {
		retired := row.Label != placeholder
		if want := row.Name != "untouched"; retired != want {
			t.Errorf("%s: retired = %v, want %v (label %q)", row.Name, retired, want, row.Label)
		}
	}
	if rows[1].Permissions != `["wallets:list"]` || rows[0].Permissions != "[]" {
		t.Errorf("the retirement changed permissions: %+v", rows)
	}
}

// The console's own boot, twice, against this schema as fiatless_admin: needs FIATLESS_CONSOLE_NODE_BIN (a Node 24
// bin directory) and the console's node_modules.
func TestAnEmptiedSeededRoleStaysEmptyAcrossAConsoleRestart(t *testing.T) {
	nodeBin := os.Getenv("FIATLESS_CONSOLE_NODE_BIN")
	if nodeBin == "" {
		t.Skip("FIATLESS_CONSOLE_NODE_BIN is not set")
	}
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	// An upgraded database: operator is still migration 19's empty placeholder; observer was filled by a console
	// that kept the label.
	mustExec(t, db, `INSERT INTO admin_roles (name, label, permissions) VALUES ('operator', ?, '[]'), ('observer', ?, '["wallets:list"]')`,
		rolePlaceholderLabel(t), rolePlaceholderLabel(t))

	fields := map[string]string{}
	for _, part := range strings.Fields(testutil.PostgresRoleDSN(t, db, testutil.PostgresAdminRole)) {
		key, value, _ := strings.Cut(part, "=")
		fields[key] = value
	}
	dsn := (&url.URL{
		Scheme: "postgresql", User: url.UserPassword(fields["user"], fields["password"]),
		Host: fields["host"] + ":" + fields["port"], Path: "/" + fields["dbname"],
	}).String()
	console, err := filepath.Abs(filepath.Join("..", "..", "..", "frontend", "admin-app"))
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(filepath.Join(console, "node_modules", ".bin", "tsx"), "seedRoles.e2e.ts")
	command.Dir = console
	command.Env = append(os.Environ(),
		"PATH="+nodeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"SEED_ROLES_DATABASE_URL="+dsn,
		"ADMINFORTH_SECRET=seed-roles-e2e-0123456789abcdef-secret",
	)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("the console's seeding: %v\n%s", err, output)
	}

	type seeded struct {
		Created []string `json:"created"`
		Filled  []string `json:"filled"`
		Failed  []any    `json:"failed"`
	}
	type role struct {
		Label       string   `json:"label"`
		Permissions []string `json:"permissions"`
	}
	type audit struct {
		Action  string `json:"action"`
		ActorID string `json:"actor_id"`
	}
	var result struct {
		First              seeded  `json:"first"`
		OperatorAfterFirst role    `json:"operatorAfterFirst"`
		Edits              []any   `json:"edits"`
		Restart            seeded  `json:"restart"`
		Operator           role    `json:"operator"`
		Merchant           role    `json:"merchant"`
		Observer           role    `json:"observer"`
		OperatorAudits     []audit `json:"operatorAudits"`
		MerchantAudits     []audit `json:"merchantAudits"`
		ObserverAudits     []audit `json:"observerAudits"`
	}
	found := false
	for _, line := range strings.Split(string(output), "\n") {
		if rest, ok := strings.CutPrefix(line, "SEED_ROLES_RESULT "); ok {
			if err := json.Unmarshal([]byte(rest), &result); err != nil {
				t.Fatal(err)
			}
			found = true
			t.Logf("console: %s", rest)
		}
	}
	if !found {
		t.Fatalf("the console printed no result:\n%s", output)
	}

	if !slices.Equal(result.First.Created, []string{"merchant"}) ||
		!slices.Equal(result.First.Filled, []string{"operator"}) || len(result.First.Failed) != 0 {
		t.Fatalf("first boot = %+v, want merchant created and only the empty operator placeholder filled", result.First)
	}
	if result.OperatorAfterFirst.Label == rolePlaceholderLabel(t) ||
		!slices.Contains(result.OperatorAfterFirst.Permissions, "custom:withdrawals.create") {
		t.Fatalf("the filled placeholder = %+v, want the seed's label and grants", result.OperatorAfterFirst)
	}
	if len(result.Edits) != 3 || slices.ContainsFunc(result.Edits, func(edit any) bool { return edit != nil }) {
		t.Fatalf("the roles editor refused to empty the roles: %v", result.Edits)
	}

	if len(result.Restart.Created)+len(result.Restart.Filled)+len(result.Restart.Failed) != 0 {
		t.Errorf("the restart seeded %+v, want nothing", result.Restart)
	}
	if len(result.Operator.Permissions) != 0 || len(result.Merchant.Permissions) != 0 || len(result.Observer.Permissions) != 0 {
		t.Errorf("after a restart the emptied roles hold operator %v, merchant %v, observer %v", result.Operator.Permissions,
			result.Merchant.Permissions, result.Observer.Permissions)
	}
	if result.Observer.Label == rolePlaceholderLabel(t) {
		t.Errorf("the saved observer placeholder kept its label %q", result.Observer.Label)
	}
	// One audit row per write: the console's seeding, then the administrator's save.
	want := []audit{{"admin_console.admin_roles.seed", "console-startup"}, {"admin_console.admin_roles.edit", "owner@example.com"}}
	if !slices.Equal(result.OperatorAudits, want) || !slices.Equal(result.MerchantAudits, want) ||
		!slices.Equal(result.ObserverAudits, want[1:]) {
		t.Errorf("audit trail: operator %+v, merchant %+v, observer %+v, want %+v (observer: the save only)",
			result.OperatorAudits, result.MerchantAudits, result.ObserverAudits, want)
	}
}

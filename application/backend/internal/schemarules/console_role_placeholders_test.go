package schemarules

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The old role placeholders could exist only on an upgraded database: no fence keeps their label any more, and the
// role administration guard is the one trigger on the roles.
func TestTheRolesKeepOnlyTheirAdministrationGuard(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var triggers []string
	if err := db.Raw(`SELECT tgname FROM pg_trigger WHERE tgrelid = 'public.admin_roles'::regclass AND NOT tgisinternal
		ORDER BY tgname`).Scan(&triggers).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(triggers, []string{"admin_roles_role_administration_guard"}) {
		t.Errorf("admin_roles triggers = %v, want only the role administration guard", triggers)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		mustExec(t, console, `INSERT INTO admin_roles (name, label, permissions) VALUES ('planted', ?, '[]')`,
			"Seeded at version 19 from an existing account; the console fills the permissions on boot")
	})
}

// Runs a console script against db as fiatless_admin and returns the JSON it printed after marker. Needs
// FIATLESS_CONSOLE_NODE_BIN (a Node 26 bin directory) and the console's node_modules.
func runConsoleScript(t *testing.T, db *gorm.DB, script, marker string, env ...string) string {
	t.Helper()
	fields := map[string]string{}
	for part := range strings.FieldsSeq(testutil.PostgresRoleDSN(t, db, testutil.PostgresAdminRole)) {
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
	command := exec.Command(filepath.Join(console, "node_modules", ".bin", "tsx"), filepath.Join("src", script))
	command.Dir = console
	command.Env = append(append(os.Environ(),
		"PATH="+consoleNodeBin(t)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CONSOLE_DATABASE_URL="+dsn,
		"ADMINFORTH_SECRET=console-e2e-0123456789abcdef-secret",
	), env...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, output)
	}
	for line := range strings.SplitSeq(string(output), "\n") {
		if rest, ok := strings.CutPrefix(line, marker+" "); ok {
			t.Logf("%s: %s", script, rest)
			return rest
		}
	}
	t.Fatalf("%s printed no result:\n%s", script, output)
	return ""
}

func consoleNodeBin(t *testing.T) string {
	t.Helper()
	nodeBin := os.Getenv("FIATLESS_CONSOLE_NODE_BIN")
	if nodeBin == "" {
		t.Skip("FIATLESS_CONSOLE_NODE_BIN is not set")
	}
	return nodeBin
}

// The console's own boot, twice, against this schema as fiatless_admin.
func TestAnEmptiedSeededRoleStaysEmptyAcrossAConsoleRestart(t *testing.T) {
	consoleNodeBin(t)
	db := testutil.NewPostgresDB(t)

	type seeded struct {
		Created []string `json:"created"`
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
	if err := json.Unmarshal([]byte(runConsoleScript(t, db, "seedRoles.e2e.ts", "SEED_ROLES_RESULT")), &result); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(result.First.Created, []string{"merchant", "observer", "operator", "approver"}) || len(result.First.Failed) != 0 {
		t.Fatalf("first boot = %+v, want the four seeded roles created", result.First)
	}
	if !slices.Contains(result.OperatorAfterFirst.Permissions, "custom:withdrawals.create") {
		t.Fatalf("the created operator = %+v, want the seed's grants", result.OperatorAfterFirst)
	}
	if len(result.Edits) != 3 || slices.ContainsFunc(result.Edits, func(edit any) bool { return edit != nil }) {
		t.Fatalf("the roles editor refused to empty the roles: %v", result.Edits)
	}

	if len(result.Restart.Created)+len(result.Restart.Failed) != 0 {
		t.Errorf("the restart seeded %+v, want nothing", result.Restart)
	}
	if len(result.Operator.Permissions) != 0 || len(result.Merchant.Permissions) != 0 || len(result.Observer.Permissions) != 0 {
		t.Errorf("after a restart the emptied roles hold operator %v, merchant %v, observer %v", result.Operator.Permissions,
			result.Merchant.Permissions, result.Observer.Permissions)
	}
	// One audit row per write: the console's seeding, then the administrator's save.
	want := []audit{{"admin_console.admin_roles.seed", "console-startup"}, {"admin_console.admin_roles.edit", "owner@example.com"}}
	for name, trail := range map[string][]audit{"operator": result.OperatorAudits, "merchant": result.MerchantAudits, "observer": result.ObserverAudits} {
		if !slices.Equal(trail, want) {
			t.Errorf("%s's audit trail = %+v, want %+v", name, trail, want)
		}
	}
}

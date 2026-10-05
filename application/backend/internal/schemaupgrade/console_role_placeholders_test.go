package schemaupgrade

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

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

const placeholderFenceSlug = "_the_console_cannot_plant_a_role_placeholder."

func placeholderFenceMigration(t *testing.T, direction string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+placeholderFenceSlug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the role placeholder fence %s migration: %v %v", direction, matches, err)
	}
	return filepath.Base(matches[0])
}

// The start fills a placeholder, so the console's own role may never write that label.
func TestTheConsoleRoleCannotWriteTheRolePlaceholderLabel(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	placeholder := rolePlaceholderLabel(t)
	// A migration may: version 19 wrote its placeholders as the schema owner.
	mustExec(t, db, `INSERT INTO admin_roles (name, label, permissions) VALUES ('legacy', ?, '[]')`, placeholder)

	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		for _, write := range []struct {
			what, query string
			args        []any
		}{
			{"create a role carrying it", `INSERT INTO admin_roles (name, label, permissions) VALUES ('planted', ?, '[]')`, []any{placeholder}},
			{"relabel a role with it", `UPDATE admin_roles SET label = ? WHERE name = 'security_admin'`, []any{placeholder}},
			{"rewrite a placeholder that keeps it", `UPDATE admin_roles SET permissions = '[]' WHERE name = 'legacy'`, nil},
		} {
			testutil.RequireRefusal(t, console.Exec(write.query, write.args...).Error,
				"42501", "reserved for its role placeholders", write.what)
		}
		// What the console does write: the start's fill and the editor's save both replace the label.
		mustExec(t, console, `UPDATE admin_roles SET label = 'Operator', permissions = '["wallets:list"]' WHERE name = 'legacy'`)
		mustExec(t, console, `INSERT INTO admin_roles (name, label, permissions) VALUES ('decoy', 'Seeded at version 19 from an existing account', '[]')`)
	})
}

// prove-reversible re-applies the up before it compares, so what the rollback leaves is checked here.
func TestThePlaceholderFenceRollbackLetsTheConsoleWriteTheLabelAgain(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	// After the head's lock and evidence blocks, which the rollback tests pin.
	_, rollback, found := strings.Cut(migrationText(t, placeholderFenceMigration(t, "down")), "$evidence$;")
	if !found {
		t.Fatal("the rollback carries no evidence block")
	}
	mustExec(t, db, strings.TrimSuffix(strings.TrimSpace(rollback), "COMMIT;"))

	var triggers []string
	if err := db.Raw(`SELECT tgname FROM pg_trigger WHERE tgrelid = 'public.admin_roles'::regclass AND NOT tgisinternal
		ORDER BY tgname`).Scan(&triggers).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(triggers, []string{"admin_roles_role_administration_guard"}) {
		t.Errorf("admin_roles triggers after the rollback = %v, want only the role administration guard", triggers)
	}
	var function string
	if err := db.Raw(`SELECT COALESCE(to_regprocedure('public.enforce_console_role_placeholder_label()')::text, '')`).
		Scan(&function).Error; err != nil || function != "" {
		t.Errorf("the fence's function after the rollback = %q, %v; want it gone", function, err)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		mustExec(t, console, `INSERT INTO admin_roles (name, label, permissions) VALUES ('planted', ?, '[]')`,
			rolePlaceholderLabel(t))
	})
}

// Runs a console script against db as fiatless_admin and returns the JSON it printed after marker. Needs
// FIATLESS_CONSOLE_NODE_BIN (a Node 24 bin directory) and the console's node_modules.
func runConsoleScript(t *testing.T, db *gorm.DB, script, marker string, env ...string) string {
	t.Helper()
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
	command := exec.Command(filepath.Join(console, "node_modules", ".bin", "tsx"), script)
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
	for _, line := range strings.Split(string(output), "\n") {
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
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	// An upgraded database: operator is still migration 19's empty placeholder; observer was filled by a console
	// that kept the label.
	mustExec(t, db, `INSERT INTO admin_roles (name, label, permissions) VALUES ('operator', ?, '[]'), ('observer', ?, '["wallets:list"]')`,
		rolePlaceholderLabel(t), rolePlaceholderLabel(t))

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
	if err := json.Unmarshal([]byte(runConsoleScript(t, db, "seedRoles.e2e.ts", "SEED_ROLES_RESULT")), &result); err != nil {
		t.Fatal(err)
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

// A delegated access administrator holds no payout door. Its doors refuse the plant now; one made before the fence
// (merchant, an account let in while it held nothing) stays empty when the console starts again.
func TestAPlantedRolePlaceholderGrantsNothingAcrossARestart(t *testing.T) {
	consoleNodeBin(t)
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	// As the Roles editor left merchant before the fence, and observer as an administrator emptied it.
	mustExec(t, db, `INSERT INTO admin_roles (name, label, permissions) VALUES ('merchant', ?, '[]'), ('observer', 'Observer', '[]')`,
		rolePlaceholderLabel(t))
	mustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'access@example.com', 'admin_console.admin_roles.create', 'admin_role', 'merchant', '{}', now())`,
		uuid.New())

	type seeded struct {
		Created []string
		Filled  []string
		Failed  []struct{ Name, Error string }
	}
	type reply struct {
		Status int
		Body   any
	}
	type role struct {
		Label       string
		Permissions []string
	}
	// Keys match case-insensitively: accessRole fills AccessRole.
	type phase struct {
		Boot                                  seeded
		AccessRole, AccessAccount, CreateMule any
		DeleteObserver, CreatePlaceholder     any
		CreateDecoy                           any
		AccessPayout, MulePayout              reply
		MuleJar                               json.RawMessage
		Merchant, Observer, Planted, Decoy    *role
		BackendCalls                          []any
	}
	run := func(name string, env ...string) phase {
		var result phase
		output := runConsoleScript(t, db, "plantedRole.e2e.ts", "PROBE_RESULT", append(env, "PROBE_PHASE="+name)...)
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	plant := run("plant")
	restart := run("restart", "PROBE_MULE_JAR="+string(plant.MuleJar))

	// The console answers JSON, or an HTML error page when a write fails below its hooks.
	field := func(body any, key string) any {
		if object, isObject := body.(map[string]any); isObject {
			return object[key]
		}
		return body
	}
	refusal := func(body any) string { return fmt.Sprint(field(body, "error")) }
	const denied = "Your role does not hold custom:withdrawals.create"

	// Premises: the owner set the delegate up through the console, and the mule is signed in but cannot pay.
	if field(plant.AccessRole, "ok") != true || field(plant.AccessAccount, "ok") != true || field(plant.CreateMule, "ok") != true {
		t.Fatalf("setup refused: access role %v, access account %v, mule %v", plant.AccessRole, plant.AccessAccount, plant.CreateMule)
	}
	for what, payout := range map[string]reply{"the delegate": plant.AccessPayout, "the mule": plant.MulePayout} {
		if payout.Status != 403 || refusal(payout.Body) != denied {
			t.Fatalf("premise: %s's payout = %+v, want 403 for the missing key", what, payout)
		}
	}

	if !strings.Contains(refusal(plant.DeleteObserver), `Deleting role "observer" needs permissions your own role does not hold`) ||
		plant.Observer == nil {
		t.Errorf("the delegate deleting the emptied observer = %v (observer now %v), want the seed ceiling's refusal",
			plant.DeleteObserver, plant.Observer)
	}
	if !strings.Contains(refusal(plant.CreatePlaceholder), "reserved for roles the console fills on start") || plant.Planted != nil {
		t.Errorf("the delegate creating a role with the placeholder label = %v, want the create hook's refusal", plant.CreatePlaceholder)
	}
	if field(plant.CreateDecoy, "ok") != true || restart.Decoy == nil || len(restart.Decoy.Permissions) != 0 {
		t.Errorf("control: a role with the retired label = %v, then %+v; want created and never filled", plant.CreateDecoy, restart.Decoy)
	}

	if boot := restart.Boot; !slices.Equal(boot.Created, []string{"operator"}) || len(boot.Filled) != 0 ||
		len(boot.Failed) != 1 || boot.Failed[0].Name != "merchant" || !strings.Contains(boot.Failed[0].Error, "created in the Roles editor") {
		t.Errorf("the start seeded %+v, want operator created, merchant reported as planted and nothing filled", boot)
	}
	if restart.Merchant == nil || len(restart.Merchant.Permissions) != 0 || restart.Observer == nil || len(restart.Observer.Permissions) != 0 {
		t.Errorf("after the start merchant = %+v and observer = %+v, want both still empty", restart.Merchant, restart.Observer)
	}
	if restart.MulePayout.Status != 403 || refusal(restart.MulePayout.Body) != denied ||
		len(plant.BackendCalls)+len(restart.BackendCalls) != 0 {
		t.Errorf("after the start the mule's payout = %+v and the backend received %v %v, want 403 and nothing",
			restart.MulePayout, plant.BackendCalls, restart.BackendCalls)
	}
}

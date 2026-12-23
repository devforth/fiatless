package schemarules

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// An AI client over MCP against the console on a real schema as fiatless_admin: each seeded role and a composed one
// with an auth secret, its tools and answers compared with what the console's own API answers the same account
// (mcp.e2e.ts asserts each one), full access only with custom:mcp.full, one audit row per call, then a revoked
// connection, a new password, ended sessions, a two-factor reset and a deleted account each ending theirs, which no
// OAuth code made before brings back, and a local client's OAuth sign-in.
func TestAnAIClientAnswersEachRoleAsTheConsoleDoes(t *testing.T) {
	consoleNodeBin(t)
	f := seedLiveFixture(t)
	f.queueWithdrawal(t, f.db)

	var result struct {
		Roles map[string]struct {
			Visible []string       `json:"visible"`
			Rows    map[string]int `json:"rows"`
			// The payout dropdown filtered by a destination: its items, or its refusal.
			Dropdown any `json:"dropdown"`
		} `json:"roles"`
		Audit struct {
			Rows        int `json:"rows"`
			Writes      int `json:"writes"`
			Connections int `json:"connections"`
		} `json:"audit"`
		Ended map[string]string `json:"ended"`
		OAuth struct {
			ExpiresIn int  `json:"expires_in"`
			ReadOnly  bool `json:"read_only"`
		} `json:"oauth"`
	}
	if err := json.Unmarshal([]byte(runConsoleScript(t, f.db, "mcp.e2e.ts", "MCP_RESULT")), &result); err != nil {
		t.Fatal(err)
	}

	roles := make([]string, 0, len(result.Roles))
	for role := range result.Roles {
		roles = append(roles, role)
	}
	slices.Sort(roles)
	if !slices.Equal(roles, []string{"auditor", "merchant", "observer", "operator", "security_admin"}) {
		t.Fatalf("compared roles %v, want four seeded ones and the composed one", roles)
	}
	admin, observer := result.Roles["security_admin"], result.Roles["observer"]
	if !slices.Contains(admin.Visible, "admin_users") || slices.Contains(observer.Visible, "admin_users") {
		t.Errorf("admin_users: the security admin's client lists %v, the observer's %v", admin.Visible, observer.Visible)
	}
	if slices.Contains(admin.Visible, "mcp_connections") {
		t.Error("the connections themselves are listed to a client")
	}
	if result.Roles["operator"].Rows["withdrawals"] < 1 {
		t.Error("the operator's client read no payout: the comparison proves nothing")
	}
	// The destination is withheld from the observer: its dropdown is refused that filter, the operator's answers it.
	if refusal, _ := result.Roles["observer"].Dropdown.(string); !strings.Contains(refusal, "destination_address") {
		t.Errorf("the observer's dropdown = %v, want the destination filter refused", result.Roles["observer"].Dropdown)
	}
	if _, answered := result.Roles["operator"].Dropdown.(float64); !answered {
		t.Errorf("the operator's dropdown = %v, want it answered", result.Roles["operator"].Dropdown)
	}
	if result.Audit.Connections < len(roles) || result.Audit.Writes < 1 || result.Audit.Rows < result.Audit.Writes {
		t.Errorf("audit = %+v, want a row per call on every connection and at least one write", result.Audit)
	}
	for _, how := range []string{"revoked", "sessions_ended", "new_password", "twofa_reset", "deleted"} {
		if !strings.Contains(strings.ToLower(result.Ended[how]), "401") &&
			!strings.Contains(strings.ToLower(result.Ended[how]), "unauthorized") {
			t.Errorf("%s: the next call answered %q, want it refused for its credentials", how, result.Ended[how])
		}
	}
	if result.OAuth.ExpiresIn != 3600 || !result.OAuth.ReadOnly {
		t.Errorf("oauth = %+v, want an hour's access token on a read-only connection", result.OAuth)
	}
}

// The console's AI client expiry (src/mcp.ts) as its own login: full access ends once the connection's latest access
// row is no grant of the last 12 hours, on the database's clock, and a connection made over 30 days ago goes. Each end
// writes its own row as the console in the same statement, never a person's action, and a row the trail refuses keeps
// the connection as it was.
func TestTheConsoleEndsFullAccessAfterTwelveHoursAndAConnectionAfterThirtyDays(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "mcp.ts"))
	if err != nil {
		t.Fatal(err)
	}
	literal := func(name string) string {
		match := regexp.MustCompile("(?s)\nexport const " + name + " = `([^`]*)`;").FindSubmatch(source)
		if match == nil {
			t.Fatalf("mcp.ts no longer holds %s as a literal", name)
		}
		return string(match[1])
	}
	fullAccess, made := literal("MCP_FULL_ACCESS_EXPIRY_SQL"), literal("MCP_CONNECTION_EXPIRY_SQL")
	db := testutil.NewPostgresDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	console, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, db, testutil.PostgresAdminRole))
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close(context.Background())

	owner := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO admin_users (id, email, password_hash, role)
		VALUES (?, 'owner@example.com', 'hash', 'security_admin')`, owner)
	// accesses: read_only/age of each row the AI clients page wrote, oldest first.
	connection := func(readOnly bool, age string, accesses ...string) string {
		id := uuid.NewString()
		testutil.MustExec(t, db, `INSERT INTO mcp_connections (id, name, secret_hash, user_id, read_only, created_at)
			VALUES (?, 'client', encode(sha256(convert_to(?, 'UTF8')), 'hex'), ?, ?, now() - ?::interval)`,
			id, id, owner, readOnly, age)
		for _, access := range accesses {
			after, ago, _ := strings.Cut(access, "/")
			testutil.MustExec(t, db, `INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id,
				after_state, metadata, occurred_at) VALUES (gen_random_uuid(), 'admin_user', 'owner@example.com',
				'admin_console.mcp_connections.access', 'mcp_connection', ?, jsonb_build_object('read_only', ?::boolean),
				'{}', now() - ?::interval)`, id, after == "true", ago)
		}
		return id
	}
	given := connection(false, "1 day", "false/1 hour")
	lapsed := connection(false, "1 day", "false/13 hours")
	regiven := connection(false, "2 days", "false/20 hours", "false/2 hours")
	revoked := connection(false, "1 day", "false/1 hour", "true/30 minutes")
	unrecorded := connection(false, "1 day")
	reading := connection(true, "1 day", "false/13 hours")
	old := connection(true, "31 days")
	young := connection(true, "29 days")

	ended := func(id any) []string {
		rows, err := console.Query(ctx, fullAccess, id)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		return ids
	}
	if got := ended(lapsed); !slices.Equal(got, []string{lapsed}) {
		t.Fatalf("the connection asked about ended %v, want only it", got)
	}
	want := []string{revoked, unrecorded}
	slices.Sort(want)
	if got := ended(nil); !slices.Equal(got, want) {
		t.Fatalf("the sweep ended %v, want %v", got, want)
	}
	if got := ended(nil); len(got) != 0 {
		t.Fatalf("a second sweep ended %v again", got)
	}
	// rows: the console's expiry rows of one action, as "target before after metadata", sorted.
	rows := func(action string) []string {
		var found []string
		if err := db.Raw(`SELECT concat_ws(' ', target_id, before_state, after_state, metadata) FROM audit_events
			WHERE actor_type = 'admin_user' AND actor_id = 'console-mcp-expiry' AND target_type = 'mcp_connection'
			  AND action = ? ORDER BY 1`, action).Scan(&found).Error; err != nil {
			t.Fatal(err)
		}
		return found
	}
	var accessRows []string
	for _, id := range []string{lapsed, revoked, unrecorded} {
		accessRows = append(accessRows, id+` {"name": "client", "read_only": false} {"read_only": true}`+
			` {"actor_role": null, "full_access_hours": 12}`)
	}
	slices.Sort(accessRows)
	if got := rows("admin_console.mcp_connections.access_expired"); !slices.Equal(got, accessRows) {
		t.Errorf("the expiry's access rows:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(accessRows, "\n"))
	}
	for id, full := range map[string]bool{given: true, regiven: true, lapsed: false, revoked: false,
		unrecorded: false, reading: false} {
		var readOnly bool
		if err := db.Raw(`SELECT read_only FROM mcp_connections WHERE id = ?`, id).Scan(&readOnly).Error; err != nil {
			t.Fatal(err)
		}
		if readOnly == full {
			t.Errorf("connection %s: read_only %v, want full access %v", id, readOnly, full)
		}
	}
	if _, err := console.Exec(ctx, made); err != nil {
		t.Fatal(err)
	}
	var left []string
	if err := db.Raw(`SELECT id::text FROM mcp_connections WHERE id IN (?, ?)`, old, young).Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, []string{young}) {
		t.Errorf("connections left of the 31- and 29-day-old ones: %v, want only the younger", left)
	}
	goneRows := []string{old + ` {"name": "client", "read_only": true, "oauth_client_id": null}` +
		` {"actor_role": null, "connection_days": 30}`}
	if got := rows("admin_console.mcp_connections.expired"); !slices.Equal(got, goneRows) {
		t.Errorf("the expiry's connection rows: %v, want %v", got, goneRows)
	}

	// The trail refuses the console's rows: nothing ends unrecorded.
	stale, lapsing := connection(true, "40 days"), connection(false, "1 day", "false/13 hours")
	testutil.MustExec(t, db, `REVOKE INSERT ON audit_events FROM `+testutil.PostgresAdminRole)
	_, fullErr := console.Exec(ctx, fullAccess, nil)
	_, madeErr := console.Exec(ctx, made)
	testutil.MustExec(t, db, `GRANT INSERT ON audit_events TO `+testutil.PostgresAdminRole)
	if fullErr == nil || madeErr == nil {
		t.Fatalf("with no audit row allowed the expiry answered %v and %v, want both refused", fullErr, madeErr)
	}
	var kept int
	if err := db.Raw(`SELECT count(*) FROM mcp_connections WHERE id = ? OR (id = ? AND NOT read_only)`, stale, lapsing).
		Scan(&kept).Error; err != nil {
		t.Fatal(err)
	}
	if kept != 2 {
		t.Errorf("%d of the two connections stayed as they were while the trail refused their rows", kept)
	}
}

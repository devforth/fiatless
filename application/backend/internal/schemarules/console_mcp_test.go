package schemarules

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// An AI client over MCP against the console on a real schema as fiatless_admin: each seeded role and a composed one
// with an auth secret, its tools and answers compared with what the console's own API answers the same account
// (mcp.e2e.ts asserts each one), full access only with custom:mcp.full, one audit row per call, then a revoked
// connection, a two-factor reset and a deleted account each ending theirs, and a local client's OAuth sign-in.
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
		t.Fatalf("compared roles %v, want the four seeded and the composed one", roles)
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
	for _, how := range []string{"revoked", "sessions_ended", "twofa_reset", "deleted"} {
		if !strings.Contains(strings.ToLower(result.Ended[how]), "401") &&
			!strings.Contains(strings.ToLower(result.Ended[how]), "unauthorized") {
			t.Errorf("%s: the next call answered %q, want it refused for its credentials", how, result.Ended[how])
		}
	}
	if result.OAuth.ExpiresIn != 3600 || !result.OAuth.ReadOnly {
		t.Errorf("oauth = %+v, want an hour's access token on a read-only connection", result.OAuth)
	}
}

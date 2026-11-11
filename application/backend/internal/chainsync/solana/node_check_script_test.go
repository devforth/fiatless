package solana_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scripts/nodes/verify-solana-node.sh prints the endpoint's scheme and host, never its user info, path or query, and
// blanks every piece of them a node echoes back in what the script prints of its answers.
func TestTheNodeCheckScriptPrintsNoPartOfTheURLsKey(t *testing.T) {
	for _, tool := range []string{"bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed: %v", tool, err)
		}
	}
	const user, password, pathKey, queryKey = "zzuser", "ZZSECRETPASS", "ZZPATHKEY123", "ZZQUERYKEY999"
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		answer := map[string]any{"jsonrpc": "2.0", "id": 1}
		switch request.Method {
		case "getSlot":
			answer["result"] = 300000000
		case "getGenesisHash":
			answer["result"] = queryKey
		case "getBlocks":
			answer["error"] = map[string]any{"code": -32602, "message": "range refused for key " + pathKey}
		case "getBlock":
			answer["error"] = map[string]any{"code": -32001, "message": "denied for " + user + ":" + password}
		default:
			answer["result"] = []any{}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(node.Close)
	url := strings.Replace(node.URL, "http://", "http://"+user+":"+password+"@", 1) + "/v2/" + pathKey +
		"?api-key=" + queryKey
	output, _ := exec.Command("bash", filepath.Join("..", "..", "..", "..", "..", "scripts", "nodes",
		"verify-solana-node.sh"), url, "devnet").CombinedOutput()
	text := string(output)
	if !strings.Contains(text, "NOT USABLE") {
		t.Fatalf("the check did not judge the node:\n%s", text)
	}
	for _, secret := range []string{user, password, pathKey, queryKey} {
		if strings.Contains(text, secret) {
			t.Errorf("the check prints %q of the URL:\n%s", secret, text)
		}
	}
	if !strings.Contains(text, "endpoint: "+node.URL+"\n") || !strings.Contains(text, "range refused for key <redacted>") {
		t.Errorf("the check no longer names the host, or no longer quotes the node's own words:\n%s", text)
	}
}

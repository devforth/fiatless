package solana_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runs scripts/nodes/verify-solana-node.sh against a node answering each method as answer says.
func runNodeCheck(t *testing.T, answer func(method string, r *http.Request, w http.ResponseWriter) any,
	url func(base string) string) (string, error) {
	t.Helper()
	for _, tool := range []string{"bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed: %v", tool, err)
		}
	}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		reply := map[string]any{"jsonrpc": "2.0", "id": 1}
		switch request.Method {
		case "getSlot":
			reply["result"] = 300000000
		case "getGenesisHash":
			reply["result"] = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG"
		default:
			body := answer(request.Method, r, w)
			if body == nil {
				return
			}
			if failure, ok := body.(map[string]any); ok && failure["code"] != nil {
				reply["error"] = failure
			} else {
				reply["result"] = body
			}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(node.Close)
	output, err := exec.Command("bash", filepath.Join("..", "..", "..", "..", "..", "scripts", "nodes",
		"verify-solana-node.sh"), url(node.URL), "devnet").CombinedOutput()
	return string(output), err
}

// What a node serving the lane answers.
func servesTheLane(method string, _ *http.Request, _ http.ResponseWriter) any {
	switch method {
	case "getBlock":
		return map[string]any{"blockhash": "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin", "transactions": []any{}}
	case "getBlocks":
		return []any{299999700, 299999701}
	}
	return []any{}
}

// scripts/nodes/verify-solana-node.sh prints the endpoint's scheme and host, never its user info, path or query, and
// of a node's answers only an error code: a node echoes what curl sent, which curl decodes first.
func TestTheNodeCheckScriptPrintsNoPartOfTheURLsKey(t *testing.T) {
	for _, test := range []struct {
		name, userInfo, path, query string
		secrets                     []string
	}{
		{"plain", "zzuser:ZZSECRETPASS", "/v2/ZZPATHKEY123", "?api-key=ZZQUERYKEY999",
			[]string{"zzuser", "ZZSECRETPASS", "ZZPATHKEY123", "ZZQUERYKEY999"}},
		{"percent-encoded", "zz25us%65r:zz25s%65cretkey", "/zz25p%61th", "?k=zz25qu%65ry",
			[]string{"zz25", "us%65r", "user", "secretkey", "s%65cretkey", "path", "query"}},
		{"short and not ASCII", "Ключ:K9", "/%D0%9A%D0%BB", "?k=x1",
			[]string{"Ключ", "K9", "x1", "%D0%9A", "Кл"}},
		// Unencoded, the slash ends the authority: what reads as a host is the user info.
		{"a slash in the password", "zzuser:ZZ/SECRETPASS", "/", "", []string{"zzuser", "SECRETPASS"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var base string
			text, _ := runNodeCheck(t, func(method string, r *http.Request, _ http.ResponseWriter) any {
				auth, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(r.Header.Get("Authorization"), "Basic "))
				echo := "path=" + r.URL.RequestURI() + " auth=" + string(auth)
				if method == "getSignaturesForAddress" {
					return []any{map[string]any{"signature": echo}}
				}
				return map[string]any{"code": -32602, "message": "refused " + echo, "data": echo}
			}, func(url string) string {
				base = url
				return strings.Replace(url, "http://", "http://"+test.userInfo+"@", 1) + test.path + test.query
			})
			for _, secret := range test.secrets {
				if strings.Contains(text, secret) {
					t.Errorf("the check prints %q of the URL:\n%s", secret, text)
				}
			}
			if strings.Contains(test.userInfo, "/") {
				if !strings.Contains(text, "endpoint: (not shown") || !strings.Contains(text, "NOT USABLE") {
					t.Errorf("the check did not withhold an unreadable host:\n%s", text)
				}
				return
			}
			if !strings.Contains(text, "NOT USABLE") || !strings.Contains(text, "endpoint: "+base+"\n") ||
				!strings.Contains(text, "FAIL  SN3 getBlocks over 64 slots (skip proof): JSON-RPC error -32602") {
				t.Errorf("the check did not judge the node, name its host and its error code:\n%s", text)
			}
		})
	}
}

// A node that answers nothing, or an HTML page, is not usable: only the result each check needs passes it. A node
// serving the lane is.
func TestTheNodeCheckScriptPassesOnlyTheResultsTheScannerNeeds(t *testing.T) {
	for _, test := range []struct {
		name   string
		answer func(string, *http.Request, http.ResponseWriter) any
		usable bool
	}{
		{"closes the connection", func(_ string, _ *http.Request, w http.ResponseWriter) any {
			if connection, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = connection.Close()
			}
			return nil
		}, false},
		{"answers an HTML 502", func(_ string, _ *http.Request, w http.ResponseWriter) any {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html><head><title>502 Bad Gateway</title></head><body>Bad Gateway</body></html>"))
			return nil
		}, false},
		{"answers a null result", func(string, *http.Request, http.ResponseWriter) any { return []any(nil) }, false},
		{"serves the lane", servesTheLane, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			text, err := runNodeCheck(t, test.answer, func(url string) string { return url + "/" })
			if test.usable && (err != nil || !strings.Contains(text, "USABLE — 6 of 6 requirements met")) {
				t.Fatalf("a node serving the lane was judged %v:\n%s", err, text)
			}
			if !test.usable && (err == nil || !strings.Contains(text, "NOT USABLE — 4 of 6 requirements unmet")) {
				t.Fatalf("a node that %s was judged %v:\n%s", test.name, err, text)
			}
		})
	}
}

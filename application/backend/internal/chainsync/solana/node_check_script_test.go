package solana_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runs scripts/nodes/verify-solana-node.sh against a node answering each method as answer says.
func runNodeCheck(t *testing.T, answer func(method string, r *http.Request, w http.ResponseWriter) any,
	url func(base string) string) (string, error) {
	t.Helper()
	return runNodeCheckIndented(t, "", answer, url)
}

// indent pretty-prints every answer, as some proxies do.
func runNodeCheckIndented(t *testing.T, indent string,
	answer func(method string, r *http.Request, w http.ResponseWriter) any, url func(base string) string) (string, error) {
	t.Helper()
	return runNodeCheckWith(t, indent, answer, url, "devnet")
}

func runNodeCheckWith(t *testing.T, indent string, answer func(method string, r *http.Request, w http.ResponseWriter) any,
	url func(base string) string, args ...string) (string, error) {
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
		case "getLatestBlockhash":
			reply["result"] = map[string]any{"context": map[string]any{"apiVersion": "3.0.6", "slot": 300000000},
				"value": map[string]any{"blockhash": "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin",
					"lastValidBlockHeight": 287000150}}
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
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", indent)
		_ = encoder.Encode(reply)
	}))
	t.Cleanup(node.Close)
	// SS-04: the keyed URL comes from the environment, never a command line any user of the host can read.
	endpoint := url(node.URL)
	cmd := exec.Command("bash", append([]string{filepath.Join("..", "..", "..", "..", "..", "scripts", "nodes",
		"verify-solana-node.sh"), "-"}, args...)...)
	// The closing 30-read rate observation sleeps 0.1 s a read and is never asserted: a no-op sleep skips its pacing.
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Each curl's command line, as ps would show it.
	realCurl, _ := exec.LookPath("curl")
	argv := filepath.Join(shim, "argv")
	if err := os.WriteFile(filepath.Join(shim, "curl"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+argv+
		"'\nexec '"+realCurl+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"),
		"SOLANA_NODE_URL="+endpoint)
	output, err := cmd.CombinedOutput()
	lines, _ := os.ReadFile(argv)
	host := strings.TrimPrefix(node.URL, "http://")
	for _, part := range append(strings.Split(strings.TrimPrefix(endpoint, "http://"), host), endpoint) {
		if part = strings.Trim(part, "@/"); part != "" && strings.Contains(string(lines), part) {
			t.Errorf("a curl command line carries %q of the node's URL:\n%s", part, lines)
		}
	}
	if !strings.Contains(string(lines), "-K -") {
		t.Errorf("curl did not read its URL from standard input:\n%s", lines)
	}
	return string(output), err
}

// What a node serving the lane answers: a full archive among them.
func servesTheLane(method string, r *http.Request, w http.ResponseWriter) any {
	return servesTheLaneFrom(0)(method, r, w)
}

// A node serving the lane whose block store starts at first.
func servesTheLaneFrom(first int) func(string, *http.Request, http.ResponseWriter) any {
	return func(method string, _ *http.Request, _ http.ResponseWriter) any {
		switch method {
		case "getBlock":
			return map[string]any{"blockhash": "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin", "transactions": []any{},
				"blockTime": 1763300000, "blockHeight": 287000000}
		case "getBlocks":
			return []any{299999700, 299999701}
		case "getFirstAvailableBlock":
			return first
		}
		return []any{}
	}
}

// D-SOL-2 (PROV-40): a node whose block store starts above the history floor fails every new wallet's history, so the
// check refuses it naming both slots, and passes it once the floor configured is at or above its first block.
func TestTheNodeCheckScriptComparesTheFirstAvailableBlockWithTheHistoryFloor(t *testing.T) {
	pruned := servesTheLaneFrom(523108890)
	for _, test := range []struct {
		floor, want string
		usable      bool
	}{
		{"0", "FAIL  SN4 first available block 523108890 is above the history floor 0", false},
		{"523108889", "FAIL  SN4 first available block 523108890 is above the history floor 523108889", false},
		{"523108890", "PASS  SN4 first available block 523108890 at or below the history floor 523108890", true},
	} {
		text, err := runNodeCheckWith(t, "", pruned, func(url string) string { return url + "/" }, "devnet", test.floor)
		if !strings.Contains(text, test.want) || (err == nil) != test.usable {
			t.Fatalf("floor %s: the check read (%v):\n%s\nwant %q", test.floor, err, text, test.want)
		}
	}
}

// Codex R07: payouts and sweeps sign under the scanner's block and count a blockhash's age in its heights, and the
// scanner reads one transaction list per block, so a node whose block lacks either passed the check and stopped every
// Solana send. Codex R09: the floor's advice no longer sends an existing install past its wallets' history.
func TestTheNodeCheckScriptNeedsTheBlocksHeightAndItsOneTransactionList(t *testing.T) {
	for _, test := range []struct {
		name, want string
		block      map[string]any
	}{
		{"no height", "FAIL  SN5 getBlock as json accounts at maxSupportedTransactionVersion 1: the block carries no " +
			"blockHeight", map[string]any{"transactions": []any{}}},
		{"a null height", "the block carries no blockHeight",
			map[string]any{"transactions": []any{}, "blockHeight": nil}},
		{"a height of zero", "the block carries no blockHeight",
			map[string]any{"transactions": []any{}, "blockHeight": 0}},
		{"no transaction list", "the block carries no transaction list, or more than one",
			map[string]any{"blockHeight": 287000000}},
		{"a null transaction list", "the block carries no transaction list, or more than one",
			map[string]any{"transactions": nil, "blockHeight": 287000000}},
	} {
		t.Run(test.name, func(t *testing.T) {
			text, err := runNodeCheck(t, func(method string, r *http.Request, w http.ResponseWriter) any {
				if method == "getBlock" {
					test.block["blockhash"] = "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"
					return test.block
				}
				return servesTheLane(method, r, w)
			}, func(url string) string { return url + "/" })
			if err == nil || !strings.Contains(text, test.want) || !strings.Contains(text, "NOT USABLE — 1 of 6") {
				t.Fatalf("the check read (%v):\n%s\nwant %q", err, text, test.want)
			}
		})
	}
	text, _ := runNodeCheckWith(t, "", servesTheLaneFrom(523108890), func(url string) string { return url + "/" },
		"devnet", "0")
	if !strings.Contains(text, "use a node that keeps blocks from 0, and raise SOLANA_HISTORY_FLOOR_SLOT to "+
		"523108890 only where no deposit wallet needs an earlier slot") {
		t.Fatalf("the floor's advice reads:\n%s", text)
	}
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

// L26-12: a busy node is judged by its HTTP status or its JSON-RPC code, never its body or message: a 429 or a 503
// asking to be retried later, whatever it carries, is inconclusive; a capability refusal that mentions a rate limit is
// a failure; and a pretty-printed answer is read as a compact one.
func TestTheNodeCheckScriptJudgesRateByStatusAndCodeAlone(t *testing.T) {
	refuse := func(status int, contentType, body string, retry bool) func(string, *http.Request, http.ResponseWriter) any {
		return func(_ string, _ *http.Request, w http.ResponseWriter) any {
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			}
			if retry {
				w.Header().Set("Retry-After", "1")
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return nil
		}
	}
	const inconclusive = "INCONCLUSIVE — 4 of 6 could not be judged"
	for _, test := range []struct {
		name, indent, want string
		answer             func(string, *http.Request, http.ResponseWriter) any
	}{
		{"nginx's 429 page", "", inconclusive, refuse(http.StatusTooManyRequests, "text/html",
			"<html><head><title>429 Too Many Requests</title></head><body><center><h1>429 Too Many Requests</h1>"+
				"</center><hr><center>nginx</center></body></html>", false)},
		{"a plain 429", "", inconclusive, refuse(http.StatusTooManyRequests, "text/plain", "Too Many Requests", false)},
		{"an empty 429", "", inconclusive, refuse(http.StatusTooManyRequests, "", "", false)},
		{"a 503 to retry later", "", inconclusive, refuse(http.StatusServiceUnavailable, "", "", true)},
		{"JSON-RPC error 429", "", inconclusive, func(string, *http.Request, http.ResponseWriter) any {
			return map[string]any{"code": 429, "message": "Too many requests for a specific RPC call"}
		}},
		{"a 503 that asks for nothing", "", "FAIL  SN3 getBlocks over 64 slots (skip proof): HTTP 503",
			refuse(http.StatusServiceUnavailable, "text/plain", "Service Unavailable", false)},
		{"a capability refusal naming a rate limit", "",
			"FAIL  SN3 getBlocks over 64 slots (skip proof): JSON-RPC error -32602",
			func(string, *http.Request, http.ResponseWriter) any {
				return map[string]any{"code": -32602, "message": "Invalid params: rate limit is 5 slots per request"}
			}},
		{"pretty-printed answers", "  ", "USABLE — 6 of 6 requirements met", servesTheLane},
	} {
		t.Run(test.name, func(t *testing.T) {
			text, err := runNodeCheckIndented(t, test.indent, test.answer, func(url string) string { return url + "/" })
			if !strings.Contains(text, test.want) {
				t.Fatalf("the check read (%v):\n%s\nwant %q", err, text, test.want)
			}
			var exit *exec.ExitError
			if test.want == inconclusive && (!errors.As(err, &exit) || exit.ExitCode() != 3) {
				t.Fatalf("an inconclusive check exited %v, want 3:\n%s", err, text)
			}
		})
	}
}

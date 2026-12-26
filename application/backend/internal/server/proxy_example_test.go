package server

import (
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
)

// The nginx example of operate/connect/tls-proxy.md keeps each api route to the callers that hold its key: a route
// that takes an operator scope to your own network, a payout request to your backend, the rest to both, and none to
// anyone else, however a path nginx does not clean is spelled. Each location is chosen as nginx chooses it.
func TestTheProxyExampleKeepsEachRouteToItsCallers(t *testing.T) {
	page, err := os.ReadFile("../../../frontend/docs-site/operate/connect/tls-proxy.md")
	if err != nil {
		t.Fatal(err)
	}
	locations := proxyExampleLocations(t, string(page))
	sample := regexp.MustCompile(`\{[a-z_]+\}`)
	operator := func(scope apiauth.Scope) bool { return strings.HasPrefix(string(scope), "admin:") }
	for _, route := range apiRoutePolicyDefinitions {
		want := []string{"backend", "own"}
		switch {
		case slices.ContainsFunc(route.scopes, operator):
			want = []string{"own"}
		case route.method == "POST" && route.path == "/api/v1/payouts":
			want = []string{"backend"}
		}
		path := sample.ReplaceAllString(route.path, "0b0e7c3a-9a5e-4c64-9a52-6a7e0c5f0d11")
		for _, spelled := range []string{path, path + "/", path + ";x=1"} {
			if spelled != path && len(want) == 2 {
				continue
			}
			if got := locations.callers(t, route.method, spelled); !slices.Equal(got, want) {
				t.Errorf("%s %s reaches the api from %v through the example, want %v", route.method, spelled, got, want)
			}
		}
	}
}

// The callers the example names, and an address of each.
var proxyCallers = []struct {
	name    string
	address netip.Addr
}{
	{"backend", netip.MustParseAddr("203.0.113.10")},
	{"own", netip.MustParseAddr("10.1.2.3")},
	{"anyone", netip.MustParseAddr("192.0.2.10")},
}

type proxyLocation struct {
	modifier, pattern string
	// allow and deny rules in order, and those a limit_except GET block holds for the other methods.
	rules, rulesOtherThanGet [][2]string
	limited                  bool
}

type proxyLocations []proxyLocation

// The locations of the example's api server, in order.
func proxyExampleLocations(t *testing.T, page string) proxyLocations {
	t.Helper()
	example := regexp.MustCompile("(?s)```nginx\n(.*?)```").FindStringSubmatch(page)
	if example == nil {
		t.Fatal("tls-proxy.md holds no nginx example")
	}
	var server []string
	for block := range strings.SplitSeq(example[1], "\nserver {") {
		if strings.Contains(block, "server_name pay.example.com;") {
			server = strings.Split(block, "\n")
		}
	}
	var locations proxyLocations
	current := -1
	inLimit := false
	for _, line := range server {
		fields := strings.Fields(strings.TrimSuffix(strings.TrimSpace(line), ";"))
		switch {
		case len(fields) >= 3 && fields[0] == "location" && fields[len(fields)-1] == "{":
			location := proxyLocation{pattern: fields[len(fields)-2]}
			if len(fields) == 4 {
				location.modifier = fields[1]
			}
			locations, current = append(locations, location), len(locations)
		case len(fields) == 3 && fields[0] == "limit_except" && fields[1] == "GET" && current >= 0:
			inLimit, locations[current].limited = true, true
		case len(fields) == 2 && (fields[0] == "allow" || fields[0] == "deny"):
			switch {
			case current < 0:
				t.Fatalf("the example's api server holds %q outside a location, which this test does not read", line)
			case inLimit:
				locations[current].rulesOtherThanGet = append(locations[current].rulesOtherThanGet, [2]string(fields))
			default:
				locations[current].rules = append(locations[current].rules, [2]string(fields))
			}
		case len(fields) == 1 && fields[0] == "}":
			if inLimit {
				inLimit = false
			} else {
				current = -1
			}
		}
	}
	if len(locations) < 5 {
		t.Fatalf("read %d locations from the example's api server; the parse lost it", len(locations))
	}
	return locations
}

// The callers the example lets call method on path: the location is an exact match, else the longest prefix unless it
// is not ^~ and a regex matches, in order.
func (l proxyLocations) callers(t *testing.T, method, path string) []string {
	t.Helper()
	chosen := -1
	for i, location := range l {
		switch {
		case location.modifier == "=" && location.pattern == path:
			return location.admits(t, method)
		case (location.modifier == "" || location.modifier == "^~") && strings.HasPrefix(path, location.pattern) &&
			(chosen < 0 || len(location.pattern) > len(l[chosen].pattern)):
			chosen = i
		}
	}
	if chosen < 0 || l[chosen].modifier != "^~" {
		for _, location := range l {
			if location.modifier == "~" && regexp.MustCompile(location.pattern).MatchString(path) {
				return location.admits(t, method)
			}
		}
	}
	if chosen < 0 {
		t.Fatalf("no location of the example takes %s", path)
	}
	return l[chosen].admits(t, method)
}

// nginx's access check: the first rule that matches the address decides, and an address no rule matches is let in.
func (location proxyLocation) admits(t *testing.T, method string) []string {
	t.Helper()
	rules := location.rules
	if method != "GET" && location.limited {
		rules = location.rulesOtherThanGet
	}
	var admitted []string
	for _, caller := range proxyCallers {
		allowed := true
		for _, rule := range rules {
			matches := rule[1] == "all"
			if !matches {
				prefix, err := netip.ParsePrefix(rule[1])
				if err != nil {
					address, err := netip.ParseAddr(rule[1])
					if err != nil {
						t.Fatalf("the example's rule %v names no address", rule)
					}
					prefix = netip.PrefixFrom(address, address.BitLen())
				}
				matches = prefix.Contains(caller.address)
			}
			if matches {
				allowed = rule[0] == "allow"
				break
			}
		}
		if allowed {
			admitted = append(admitted, caller.name)
		}
	}
	return admitted
}

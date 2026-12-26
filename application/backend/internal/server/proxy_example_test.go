package server

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
)

// A location the nginx example of operate/connect/tls-proxy.md opens to your own network alone, for every method or, by
// limit_except, for a write.
var ownNetworkLocation = regexp.MustCompile(
	`location ~ (\S+) \{\n\s+(limit_except GET \{\n\s+)?allow 10\.0\.0\.0/8;\n\s+deny all;`)

func TestTheProxyExampleOpensNoOperatorRouteToOthers(t *testing.T) {
	page, err := os.ReadFile("../../../frontend/docs-site/operate/connect/tls-proxy.md")
	if err != nil {
		t.Fatal(err)
	}
	locations, operatorRoutes := ownNetworkLocation.FindAllStringSubmatch(string(page), -1), 0
	for _, route := range apiRoutePolicyDefinitions {
		if !slices.ContainsFunc(route.scopes, func(scope apiauth.Scope) bool {
			return strings.HasPrefix(string(scope), "admin:")
		}) {
			continue
		}
		operatorRoutes++
		if !slices.ContainsFunc(locations, func(location []string) bool {
			return (location[2] == "" || route.method != "GET") && regexp.MustCompile(location[1]).MatchString(route.path)
		}) {
			t.Errorf("%s %s takes an operator scope, and no location of the example keeps it to your own network",
				route.method, route.path)
		}
	}
	if operatorRoutes == 0 {
		t.Fatal("no route takes an operator scope: the check found nothing to hold")
	}
}

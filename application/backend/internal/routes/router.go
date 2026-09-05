package routes

import (
	"net/http"
	"strings"
)

// Router is a net/http ServeMux that remembers what was mounted, so the policy
// and OpenAPI parity tests can walk the registered "METHOD /path" patterns.
// Middleware runs only for a matched route, as it did under gorilla/mux: a 404
// or 405 never reaches the authentication layer.
type Router struct {
	mux        *http.ServeMux
	middleware []func(http.Handler) http.Handler
	Patterns   []string
}

// NewRouter builds a router whose middleware wraps every handler, outermost first.
func NewRouter(middleware ...func(http.Handler) http.Handler) *Router {
	return &Router{mux: http.NewServeMux(), middleware: middleware}
}

// Handle mounts handler at pattern ("GET /api/v1/tokens/{token_id}").
func (r *Router) Handle(pattern string, handler http.Handler) {
	r.Patterns = append(r.Patterns, pattern)
	for i := len(r.middleware) - 1; i >= 0; i-- {
		handler = r.middleware[i](handler)
	}
	if strings.HasPrefix(pattern, http.MethodGet+" ") {
		handler = rejectHead(handler)
	}
	r.mux.Handle(pattern, handler)
}

func (r *Router) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	r.Handle(pattern, http.HandlerFunc(handler))
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mux.ServeHTTP(w, req)
}

// A "GET" pattern also matches HEAD in net/http. The route policy table has no
// HEAD entries, so a HEAD would fail closed as an unclassified route; refuse it
// with the 405 gorilla/mux answered, before any middleware runs.
func rejectHead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

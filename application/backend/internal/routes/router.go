package routes

import (
	"net/http"
	"strings"
)

// Records mounted patterns for the parity tests; middleware runs only for a matched route.
type Router struct {
	mux        *http.ServeMux
	middleware []func(http.Handler) http.Handler
	Patterns   []string
}

func NewRouter(middleware ...func(http.Handler) http.Handler) *Router {
	return &Router{mux: http.NewServeMux(), middleware: middleware}
}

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

// net/http matches HEAD against GET patterns; the policy table has none, so answer 405 before middleware.
func rejectHead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

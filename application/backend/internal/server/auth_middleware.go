package server

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
)

const bearerChallenge = `Bearer realm="fiatless"`

// A route missing from the policy table and the public set fails closed.
func authorizeAPI(verifier *apiauth.Verifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// r.Pattern is "METHOD /path/{var}"; the policy table keys on the path half.
			pathTemplate := r.Pattern
			if _, path, ok := strings.Cut(r.Pattern, " "); ok {
				pathTemplate = path
			}

			scopes, protected := requiredScopes(r.Method, pathTemplate)
			if !protected {
				if publicRoutePatterns[r.Pattern] {
					next.ServeHTTP(w, r)
					return
				}
				applog.L().Error("registered route has no authorization policy",
					slog.String("request_id", reqctx.RequestID(r.Context())),
					slog.String("method", r.Method),
					slog.String("path_template", pathTemplate),
				)
				respondInternal(w, r)
				return
			}

			secret, ok := bearerCredential(r.Header)
			if !ok {
				respondUnauthorized(w, r)
				return
			}
			principal, ok := verifier.Authenticate(secret)
			if !ok {
				respondUnauthorized(w, r)
				return
			}

			if !principal.HasAll(scopes...) {
				apperr.WriteError(w, r, http.StatusForbidden, apperr.Detail{Code: "permission_denied", Message: "permission denied"})
				return
			}

			next.ServeHTTP(w, r.WithContext(apiauth.WithPrincipal(r.Context(), principal)))
		})
	}
}

func bearerCredential(header http.Header) (string, bool) {
	values := header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	parts := strings.Fields(values[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

func respondUnauthorized(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("WWW-Authenticate", bearerChallenge)
	apperr.WriteError(w, r, http.StatusUnauthorized, apperr.Detail{Code: "authentication_required", Message: "authentication required"})
}

func respondInternal(w http.ResponseWriter, r *http.Request) {
	apperr.WriteError(w, r, http.StatusInternalServerError, apperr.Detail{Code: "internal_error", Message: "internal error"})
}

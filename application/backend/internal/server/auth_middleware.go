package server

import (
	"log/slog"
	"net/http"
	"strings"

	"fiatless/internal/apiauth"
	"fiatless/internal/applog"
	"fiatless/internal/reqctx"
	"fiatless/pkg/utils"
)

const bearerChallenge = `Bearer realm="fiatless"`

// authorizeAPI authenticates and authorizes every registered
// /api/v1 route; a route missing from the policy table fails closed. db holds
// the shared rate-limit counters; nil degrades to no limiting.
func authorizeAPI(verifier *apiauth.Verifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// r.Pattern is the registered "METHOD /path/{var}"; the policy
			// table is keyed by its path half.
			pathTemplate := r.Pattern
			if _, path, ok := strings.Cut(r.Pattern, " "); ok {
				pathTemplate = path
			}

			scopes, protected := requiredScopes(r.Method, pathTemplate)
			publicErrors := usesPublicErrorContract(r.Method, pathTemplate)
			if !protected {
				if !strings.HasPrefix(r.URL.Path, "/api/v1") {
					next.ServeHTTP(w, r)
					return
				}
				applog.L().Error("registered API route has no authorization policy",
					slog.String("request_id", reqctx.RequestID(r.Context())),
					slog.String("method", r.Method),
					slog.String("path_template", pathTemplate),
				)
				utils.RespondWithError(w, http.StatusInternalServerError, "internal error", reqctx.RequestID(r.Context()))
				return
			}

			secret, ok := bearerCredential(r.Header)
			if !ok {
				respondUnauthorized(w, r, publicErrors)
				return
			}
			// Every credential is a digest in the configured key set, compared
			// in constant time. There is nothing to ask a database, so there is
			// no infrastructure failure here that could be mistaken for a "no".
			principal, ok := verifier.Authenticate(secret)
			if !ok {
				respondUnauthorized(w, r, publicErrors)
				return
			}

			if !principal.HasAll(scopes...) {
				if publicErrors {
					respondPublicError(w, r, http.StatusForbidden, "permission_denied", "permission denied")
				} else {
					utils.RespondWithError(w, http.StatusForbidden, "forbidden", reqctx.RequestID(r.Context()))
				}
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

func respondUnauthorized(w http.ResponseWriter, r *http.Request, publicErrors bool) {
	w.Header().Set("WWW-Authenticate", bearerChallenge)
	if publicErrors {
		respondPublicError(w, r, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	utils.RespondWithError(w, http.StatusUnauthorized, "unauthorized", reqctx.RequestID(r.Context()))
}

func respondInternal(w http.ResponseWriter, r *http.Request, publicErrors bool) {
	if publicErrors {
		respondPublicError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	utils.RespondWithError(w, http.StatusInternalServerError, "internal error", reqctx.RequestID(r.Context()))
}

func respondPublicError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	_ = utils.RespondWithJSON(w, status, struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}{
		Error: struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}{Code: code, Message: message},
		RequestID: reqctx.RequestID(r.Context()),
	})
}

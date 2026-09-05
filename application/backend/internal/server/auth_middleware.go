package server

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"gorm.io/gorm"

	"fiatless/internal/apiauth"
	"fiatless/internal/applog"
	"fiatless/internal/reqctx"
	"fiatless/pkg/utils"
)

const bearerChallenge = `Bearer realm="fiatless"`

// authorizeAPI authenticates, rate limits and authorizes every registered
// /api/v1 route; a route missing from the policy table fails closed. db is the
// durable authority behind the bootstrap key set and holds the shared
// rate-limit counters; nil degrades to bootstrap keys only, no revocation, no limiting.
func authorizeAPI(verifier *apiauth.Verifier, db *gorm.DB) func(http.Handler) http.Handler {
	authority := apiauth.NewAuthority(verifier, db)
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
			principal, err := authority.Authenticate(r.Context(), secret)
			if err != nil {
				// The three credential refusals are one 401 to the caller and
				// three distinct log lines to the operator. Anything else is the
				// database failing to answer "is this revoked?", which is not a "no".
				switch {
				case errors.Is(err, apiauth.ErrCredentialUnknown):
				case errors.Is(err, apiauth.ErrCredentialRevoked),
					errors.Is(err, apiauth.ErrCredentialExpired):
					applog.L().Warn("refused a durable API credential",
						slog.String("request_id", reqctx.RequestID(r.Context())),
						slog.Any("err", err),
					)
				default:
					applog.L().Error("API credential could not be resolved",
						slog.String("request_id", reqctx.RequestID(r.Context())),
						slog.Any("err", err),
					)
					respondInternal(w, r, publicErrors)
					return
				}
				respondUnauthorized(w, r, publicErrors)
				return
			}

			// Counted before authorization, so a credential cannot spend an
			// unlimited number of requests being refused for scope. The limiter
			// keys on the authenticated principal, so an unknown credential is
			// refused above and never counted: this is not brute-force
			// protection for credential guessing, which belongs at the ingress.
			if db != nil {
				verdict, err := consumeRateLimit(r.Context(), db, principal)
				if err != nil {
					applog.L().Error("API rate limit could not be consumed",
						slog.String("request_id", reqctx.RequestID(r.Context())),
						slog.String("key_id", principal.KeyID()),
						slog.Any("err", err),
					)
					respondInternal(w, r, publicErrors)
					return
				}
				verdict.apply(w.Header())
				if !verdict.allowed {
					if publicErrors {
						respondPublicError(w, r, http.StatusTooManyRequests, "rate_limited",
							"request rate limit exceeded; retry after the interval in Retry-After")
					} else {
						utils.RespondWithError(w, http.StatusTooManyRequests, "rate limited", reqctx.RequestID(r.Context()))
					}
					return
				}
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

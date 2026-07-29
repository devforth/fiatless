package ops

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/apiauth"
)

func runCreateAPIKey(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("create-api-key", flag.ContinueOnError)
	set.SetOutput(output)
	project := set.String("project", "", "tenant the credential is bound to")
	projectName := set.String("project-name", "", "create the tenant if it does not exist yet")
	name := set.String("name", "", "what this credential is for")
	scopes := set.String("scopes", "", "granted scopes, comma separated ("+
		strings.Join(apiauth.ScopeNames(), ", ")+")")
	expiresIn := set.Duration("expires-in", 0, "optional lifetime, e.g. 720h")
	rateLimit := set.Int("rate-limit", 0, "requests per minute")
	digest := set.String("sha256", "", "adopt this digest instead of issuing a secret")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why this credential exists")
	if err := set.Parse(args); err != nil {
		return err
	}
	projectID, err := uuid.Parse(*project)
	if err != nil {
		return fmt.Errorf("-project must be a project uuid: %w", err)
	}
	parsed, err := apiauth.ParseScopeList(*scopes)
	if err != nil {
		return fmt.Errorf("-scopes: %w", err)
	}

	result, err := CreateAPIKey(ctx, db, CreateAPIKeyRequest{
		ProjectID: projectID, ProjectName: *projectName, Name: *name,
		Scopes: parsed, SHA256Digest: *digest, ExpiresIn: *expiresIn,
		RateLimitPerMin: *rateLimit, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		if errors.Is(err, ErrAPIKeyDigestExists) {
			return fmt.Errorf("%w — that credential is already durable; use list-api-keys to find it", err)
		}
		return err
	}

	if result.ProjectCreated {
		fmt.Fprintf(output, "created project %s\n", result.ProjectID)
	}
	fmt.Fprintf(output, `created api key %s
  prefix:     %s
  project:    %s
  expires at: %s
  audit event: %s
`, result.KeyID, result.KeyPrefix, result.ProjectID,
		describeExpiry(result.ExpiresAt), result.AuditEventID)
	if result.Adopted {
		fmt.Fprint(output, `
The digest was adopted, so no secret was issued: the credential in
API_AUTH_KEYS_JSON keeps working and is now revocable without a deploy.
`)
		return nil
	}
	fmt.Fprintf(output, `
Secret (shown once, never stored):

  %s

`, result.Secret)
	return nil
}

func runListAPIKeys(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("list-api-keys", flag.ContinueOnError)
	set.SetOutput(output)
	project := set.String("project", "", "only this tenant's credentials")
	if err := set.Parse(args); err != nil {
		return err
	}
	projectID := uuid.Nil
	if strings.TrimSpace(*project) != "" {
		parsed, err := uuid.Parse(*project)
		if err != nil {
			return fmt.Errorf("-project must be a project uuid: %w", err)
		}
		projectID = parsed
	}

	rows, err := ListAPIKeys(ctx, db, projectID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Fprint(output, `no durable api keys

This deployment authenticates from API_AUTH_KEYS_JSON alone. Those keys work,
but none of them can be revoked without a deploy. Adopt one with:

  fiatless create-api-key -project <uuid> -project-name <text> -name <text> \
    -scopes <a,b> -sha256 <digest from API_AUTH_KEYS_JSON> \
    -operator <name> -reason <why>
`)
		return nil
	}
	for _, row := range rows {
		fmt.Fprintf(output, "%s  %-9s %-15s %-6d/min  %s  %s\n",
			row.ID, row.Status, row.KeyPrefix, row.RateLimit,
			describeExpiry(row.ExpiresAt), row.Name)
		fmt.Fprintf(output, "    project %s  scopes %s%s\n",
			row.ProjectID, string(row.Scopes), describeRevoker(row.RevokedBy))
	}
	return nil
}

func runRevokeAPIKey(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("revoke-api-key", flag.ContinueOnError)
	set.SetOutput(output)
	key := set.String("key", "", "the credential id printed by list-api-keys")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why it is being withdrawn")
	if err := set.Parse(args); err != nil {
		return err
	}
	keyID, err := uuid.Parse(*key)
	if err != nil {
		return fmt.Errorf("-key must be an api key uuid: %w", err)
	}

	result, err := RevokeAPIKey(ctx, db, RevokeAPIKeyRequest{
		KeyID: keyID, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrAPIKeyNotFound):
			return fmt.Errorf("%w — nothing was changed; run list-api-keys to find the id", err)
		case errors.Is(err, ErrAPIKeyAlreadyRevoked):
			return fmt.Errorf("%w — the first revocation's operator and reason are kept", err)
		}
		return err
	}
	fmt.Fprintf(output, `revoked api key %s (%s)
  project:     %s
  name:        %s
  revoked at:  %s
  audit event: %s

It stops authenticating on the next request. No restart is needed, and a
digest that is also listed in API_AUTH_KEYS_JSON stays revoked.
`, result.KeyID, result.KeyPrefix, result.ProjectID, result.Name,
		result.RevokedAt.UTC().Format(time.RFC3339), result.AuditEventID)
	return nil
}

func runRotateAPIKey(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("rotate-api-key", flag.ContinueOnError)
	set.SetOutput(output)
	key := set.String("key", "", "the credential being replaced")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why it is being rotated")
	if err := set.Parse(args); err != nil {
		return err
	}
	keyID, err := uuid.Parse(*key)
	if err != nil {
		return fmt.Errorf("-key must be an api key uuid: %w", err)
	}

	result, err := RotateAPIKey(ctx, db, RotateAPIKeyRequest{
		KeyID: keyID, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrAPIKeyNotFound):
			return fmt.Errorf("%w — nothing was changed; run list-api-keys to find the id", err)
		case errors.Is(err, ErrAPIKeyAlreadyRevoked):
			return fmt.Errorf("%w — a revoked credential is replaced with create-api-key, not rotated", err)
		}
		return err
	}
	fmt.Fprintf(output, `rotated api key %s -> %s
  new prefix:  %s
  expires at:  %s
  audit events: %s (created), %s (revoked)

Secret (shown once, never stored):

  %s

The previous credential is already revoked. Deploy the new secret before the
integration's next call.
`, result.Revoked.KeyID, result.Created.KeyID, result.Created.KeyPrefix,
		describeExpiry(result.Created.ExpiresAt),
		result.Created.AuditEventID, result.Revoked.AuditEventID, result.Created.Secret)
	return nil
}

func runSetRateLimit(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("set-rate-limit", flag.ContinueOnError)
	set.SetOutput(output)
	key := set.String("key", "", "per-credential ceiling")
	project := set.String("project", "", "per-tenant ceiling")
	perMinute := set.Int("per-minute", 0, "requests per minute")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why the ceiling is changing")
	if err := set.Parse(args); err != nil {
		return err
	}
	request := SetAPIRateLimitRequest{
		RequestsPerMin: *perMinute, Operator: *operator, Reason: *reason,
	}
	if strings.TrimSpace(*key) != "" {
		parsed, err := uuid.Parse(*key)
		if err != nil {
			return fmt.Errorf("-key must be an api key uuid: %w", err)
		}
		request.KeyID = parsed
	}
	if strings.TrimSpace(*project) != "" {
		parsed, err := uuid.Parse(*project)
		if err != nil {
			return fmt.Errorf("-project must be a project uuid: %w", err)
		}
		request.ProjectID = parsed
	}

	result, err := SetAPIRateLimit(ctx, db, request)
	if err != nil {
		if errors.Is(err, ErrAPIKeyNotFound) {
			return fmt.Errorf("%w — nothing was changed", err)
		}
		return err
	}
	fmt.Fprintf(output, `%s %s rate limit: %d -> %d requests/minute
  audit event: %s

The next request is counted against the new ceiling, including inside the
minute already in progress.
`, result.Subject, result.SubjectID, result.Previous, result.Current, result.AuditEventID)
	return nil
}

func describeExpiry(value *time.Time) string {
	if value == nil {
		return "never"
	}
	return value.UTC().Format(time.RFC3339)
}

func describeRevoker(value *string) string {
	if value == nil {
		return ""
	}
	return "  revoked by " + *value
}

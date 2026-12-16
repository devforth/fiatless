package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
	"github.com/devforth/fiatless/application/backend/internal/webhooks/destination"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Not idempotency-keyed: a stored response would put the signing secret at rest; an active endpoint's url is unique.

// Error wording only: the quota trigger owns the count under a lock; counting here would race.
const maxWebhookEndpoints = 50

const pgProgramLimitExceeded = "54000"

// A 409 the API names by its own code, worded for people.
type ConflictError struct{ Code, Message string }

func (e *ConflictError) Error() string { return e.Code + ": " + e.Message }
func (e *ConflictError) Unwrap() error { return ErrExternalAPIConflict }

var errWebhookEndpointDisabled = &ConflictError{Code: "webhook_endpoint_disabled",
	Message: "the endpoint is disabled; register its URL again for a new endpoint"}

// The event types an endpoint receives, read from to_json(events): nil for every type, one a later release adds too.
type WebhookEventTypes []string

func (e *WebhookEventTypes) Scan(value any) error {
	*e = nil
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		return json.Unmarshal([]byte(typed), (*[]string)(e))
	case []byte:
		return json.Unmarshal(typed, (*[]string)(e))
	}
	return fmt.Errorf("read webhook endpoint events: unexpected %T", value)
}

// gorm reads the column only through Scan; this names its type for gorm's schema.
func (WebhookEventTypes) GormDataType() string { return "text[]" }

// Never carries the signing secret; callers derive it from the deployment key and SecretVersion.
type WebhookEndpointRecord struct {
	ID            uuid.UUID         `gorm:"column:id"`
	URL           string            `gorm:"column:url"`
	Description   *string           `gorm:"column:description"`
	SecretVersion int               `gorm:"column:secret_version"`
	Status        string            `gorm:"column:status"`
	Events        WebhookEventTypes `gorm:"column:events"`
	CreatedAt     time.Time         `gorm:"column:created_at"`
	UpdatedAt     time.Time         `gorm:"column:updated_at"`
}

// What a call sets, each nil when it leaves the value as it is: Events points at nil for every type, a description
// "" clears it.
type WebhookEndpointSettings struct {
	Description *string
	Events      *[]string
}

type RegisterWebhookEndpointParams struct {
	URL          string
	RegisteredBy string
	// A new endpoint reads what is left out as no description and every event type.
	WebhookEndpointSettings
}

type WebhookEndpointListQuery struct {
	Cursor *PageCursor
	Limit  int
	Status string
}

// An active endpoint's URL again sets what the call sends and returns it; only a creation and a rotation hand out a
// secret. A disabled endpoint's URL registers a new endpoint.
func (s *SQLExternalAPIStore) RegisterWebhookEndpoint(
	ctx context.Context,
	params RegisterWebhookEndpointParams,
) (WebhookEndpointRecord, bool, error) {
	if s == nil || s.db == nil {
		return WebhookEndpointRecord{}, false, errors.New("external API store is not initialized")
	}
	// A literal address is judged here, a name at each delivery dial by the address it resolves to then.
	private, err := destination.Load(ctx, s.db)
	if err != nil {
		return WebhookEndpointRecord{}, false, err
	}
	endpointURL, err := normalizeWebhookURL(params.URL, private.Admits)
	if err != nil {
		return WebhookEndpointRecord{}, false, &FieldError{Field: "url", Message: err.Error(), Err: ErrExternalAPIInvalid}
	}
	change, err := checkWebhookEndpointSettings(params.WebhookEndpointSettings)
	if err != nil {
		return WebhookEndpointRecord{}, false, err
	}
	registeredBy := strings.TrimSpace(params.RegisteredBy)
	if registeredBy == "" || len(registeredBy) > 128 {
		return WebhookEndpointRecord{}, false, fmt.Errorf(
			"%w: registering principal is required", ErrExternalAPIInvalid)
	}

	var (
		record  WebhookEndpointRecord
		created bool
	)
	register := func(tx *gorm.DB) error {
		existing, err := loadWebhookEndpointByURL(tx, endpointURL)
		if err != nil {
			return err
		}
		if existing != nil {
			record = *existing
			if changed, err := change.apply(tx, registeredBy, *existing); err != nil || !changed {
				return err
			}
			stored, err := loadWebhookEndpoint(tx, existing.ID)
			if err != nil {
				return err
			}
			record = *stored
			return nil
		}

		var description *string
		if change.description != nil && *change.description != "" {
			description = change.description
		}
		var events WebhookEventTypes
		if change.events != nil {
			events = *change.events
		}
		endpointID := uuid.New()
		if err := tx.Exec(`
			INSERT INTO webhook_endpoints (
				id, url, description, secret_version, status, events, created_at, updated_at
			) VALUES (?, ?, ?, 1, 'active', ?::text[], now(), now())
		`, endpointID, endpointURL, description, eventsValue(events)).Error; err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == pgProgramLimitExceeded &&
				pgErr.ConstraintName == "webhook_endpoint_quota" {
				return &ConflictError{Code: "webhook_endpoint_limit_reached", Message: fmt.Sprintf(
					"at most %d webhook endpoints can be active; disable one first", maxWebhookEndpoints)}
			}
			return fmt.Errorf("register webhook endpoint: %w", err)
		}
		if err := auditWebhookEndpoint(tx, registeredBy, "webhook_endpoint.register", endpointID, nil,
			map[string]any{"status": "active", "secret_version": 1, "events": events}); err != nil {
			return err
		}
		stored, err := loadWebhookEndpoint(tx, endpointID)
		if err != nil {
			return err
		}
		record, created = *stored, true
		return nil
	}
	err = s.db.WithContext(ctx).Transaction(register)
	// Another spelling of this URL committed first: once more, its row answers.
	if isConstraint(err, "uq_webhook_endpoints_active_url") {
		err = s.db.WithContext(ctx).Transaction(register)
	}
	if err != nil {
		return WebhookEndpointRecord{}, false, err
	}
	return record, created, nil
}

// Sets what the call sends on an active endpoint; a disabled one answers 409.
func (s *SQLExternalAPIStore) UpdateWebhookEndpoint(
	ctx context.Context,
	endpointID uuid.UUID,
	settings WebhookEndpointSettings,
	keyID string,
) (WebhookEndpointRecord, error) {
	change, err := checkWebhookEndpointSettings(settings)
	if err != nil {
		return WebhookEndpointRecord{}, err
	}
	return s.updateWebhookEndpoint(ctx, endpointID, keyID, func(tx *gorm.DB, current WebhookEndpointRecord) error {
		if current.Status != string(models.WebhookEndpointStatusActive) {
			return errWebhookEndpointDisabled
		}
		_, err := change.apply(tx, keyID, current)
		return err
	})
}

// A call's settings, checked; nil fields are left as they are.
type webhookEndpointChange struct {
	description *string
	events      *WebhookEventTypes
}

func checkWebhookEndpointSettings(settings WebhookEndpointSettings) (webhookEndpointChange, error) {
	var change webhookEndpointChange
	if settings.Description != nil {
		description := strings.TrimSpace(*settings.Description)
		if utf8.RuneCountInString(description) > 255 {
			return change, &FieldError{Field: "description", Message: "description must be at most 255 characters",
				Err: ErrExternalAPIInvalid}
		}
		change.description = &description
	}
	if settings.Events != nil {
		events, err := chosenWebhookEvents(*settings.Events)
		if err != nil {
			return change, err
		}
		change.events = &events
	}
	return change, nil
}

// The chosen types in the catalog's order, each once; nil, for every type, stays nil, and an empty list is refused.
func chosenWebhookEvents(types []string) (WebhookEventTypes, error) {
	if types == nil {
		return nil, nil
	}
	if len(types) == 0 {
		return nil, &FieldError{Field: "events", Err: ErrExternalAPIInvalid,
			Message: "events must name at least one event type; send null for every type"}
	}
	for index, name := range types {
		if !slices.Contains(webhooks.EventTypes, name) {
			field := fmt.Sprintf("events[%d]", index)
			return nil, &FieldError{Field: field, Err: ErrExternalAPIInvalid,
				Message: field + " is not an event type an endpoint can choose"}
		}
	}
	chosen := WebhookEventTypes{}
	for _, name := range webhooks.EventTypes {
		if slices.Contains(types, name) {
			chosen = append(chosen, name)
		}
	}
	return chosen, nil
}

// Writes what differs from current, with its audit row; false when nothing did.
func (c webhookEndpointChange) apply(tx *gorm.DB, keyID string, current WebhookEndpointRecord) (bool, error) {
	before, after := map[string]any{}, map[string]any{}
	description, events := current.Description, current.Events
	if c.description != nil && *c.description != stringOrEmpty(current.Description) {
		description = nil
		if *c.description != "" {
			description = c.description
		}
		before["description"], after["description"] = current.Description, description
	}
	if c.events != nil && !sameWebhookEvents(*c.events, current.Events) {
		events = *c.events
		before["events"], after["events"] = current.Events, events
	}
	if len(after) == 0 {
		return false, nil
	}
	if err := tx.Exec(`
		UPDATE webhook_endpoints SET description = ?, events = ?::text[], updated_at = clock_timestamp() WHERE id = ?
	`, description, eventsValue(events), current.ID).Error; err != nil {
		return false, fmt.Errorf("change the webhook endpoint: %w", err)
	}
	return true, auditWebhookEndpoint(tx, keyID, "webhook_endpoint.update", current.ID, before, after)
}

// NULL for every type.
func eventsValue(events WebhookEventTypes) any {
	if events == nil {
		return nil
	}
	return sqlfrag.TextArray(events)
}

func sameWebhookEvents(a, b WebhookEventTypes) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}

func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (s *SQLExternalAPIStore) ListWebhookEndpoints(
	ctx context.Context,
	query WebhookEndpointListQuery,
) ([]WebhookEndpointRecord, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("external API store is not initialized")
	}
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	statement := s.db.WithContext(ctx).
		Table("webhook_endpoints").
		Select(webhookEndpointColumns).
		Order("created_at DESC, id DESC").
		Limit(query.Limit)
	if query.Status != "" {
		statement = statement.Where("status = ?", query.Status)
	}
	if query.Cursor != nil {
		statement = statement.Where(
			"(created_at, id) < (?, ?)", query.Cursor.CreatedAt, query.Cursor.ID)
	}
	records := make([]WebhookEndpointRecord, 0, query.Limit)
	if err := statement.Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("list webhook endpoints: %w", err)
	}
	return records, nil
}

// Endpoints are never deleted, so the record of what was sent to them survives.
func (s *SQLExternalAPIStore) DisableWebhookEndpoint(
	ctx context.Context,
	endpointID uuid.UUID,
	keyID string,
) (WebhookEndpointRecord, error) {
	return s.updateWebhookEndpoint(ctx, endpointID, keyID, func(tx *gorm.DB, current WebhookEndpointRecord) error {
		if current.Status == string(models.WebhookEndpointStatusDisabled) {
			return nil
		}
		if err := tx.Exec(`
			UPDATE webhook_endpoints
			   SET status = 'disabled', updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'active'
		`, endpointID).Error; err != nil {
			return err
		}
		return auditWebhookEndpoint(tx, keyID, "webhook_endpoint.disable", endpointID,
			map[string]any{"status": current.Status}, map[string]any{"status": "disabled"})
	})
}

func (s *SQLExternalAPIStore) RotateWebhookEndpointSecret(
	ctx context.Context,
	endpointID uuid.UUID,
	keyID string,
) (WebhookEndpointRecord, error) {
	return s.updateWebhookEndpoint(ctx, endpointID, keyID, func(tx *gorm.DB, current WebhookEndpointRecord) error {
		if current.Status != string(models.WebhookEndpointStatusActive) {
			return errWebhookEndpointDisabled
		}
		if err := tx.Exec(`
			UPDATE webhook_endpoints
			   SET secret_version = secret_version + 1, updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'active'
		`, endpointID).Error; err != nil {
			return err
		}
		return auditWebhookEndpoint(tx, keyID, "webhook_endpoint.rotate_secret", endpointID,
			map[string]any{"secret_version": current.SecretVersion},
			map[string]any{"secret_version": current.SecretVersion + 1})
	})
}

func (s *SQLExternalAPIStore) updateWebhookEndpoint(
	ctx context.Context,
	endpointID uuid.UUID,
	keyID string,
	mutate func(*gorm.DB, WebhookEndpointRecord) error,
) (WebhookEndpointRecord, error) {
	if s == nil || s.db == nil {
		return WebhookEndpointRecord{}, errors.New("external API store is not initialized")
	}
	if endpointID == uuid.Nil {
		return WebhookEndpointRecord{}, fmt.Errorf(
			"%w: endpoint id is required", ErrExternalAPIInvalid)
	}
	if keyID == "" || len(keyID) > 128 {
		return WebhookEndpointRecord{}, fmt.Errorf(
			"%w: the calling key is required", ErrExternalAPIInvalid)
	}
	var record WebhookEndpointRecord
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked int64
		if err := tx.Raw(`
			SELECT 1 FROM webhook_endpoints
			 WHERE id = ? FOR UPDATE
		`, endpointID).Scan(&locked).Error; err != nil {
			return fmt.Errorf("lock webhook endpoint: %w", err)
		}
		current, err := loadWebhookEndpoint(tx, endpointID)
		if err != nil {
			return err
		}
		if err := mutate(tx, *current); err != nil {
			return err
		}
		updated, err := loadWebhookEndpoint(tx, endpointID)
		if err != nil {
			return err
		}
		record = *updated
		return nil
	})
	if err != nil {
		return WebhookEndpointRecord{}, err
	}
	return record, nil
}

// Writers take turns, so each audit row's before is what its write replaced; readers never wait.
func SetWebhookPrivateAddresses(
	ctx context.Context, db *gorm.DB, setting destination.PrivateAddresses, operator string,
) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`LOCK TABLE webhook_private_addresses IN SHARE ROW EXCLUSIVE MODE`).Error; err != nil {
			return fmt.Errorf("lock the webhook private-address setting: %w", err)
		}
		before, err := destination.Load(ctx, tx)
		if err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO webhook_private_addresses (block_private_addresses, allowlist) VALUES (?, ?::cidr[])
			ON CONFLICT (singleton) DO UPDATE
			   SET block_private_addresses = EXCLUDED.block_private_addresses, allowlist = EXCLUDED.allowlist
		`, setting.Block, sqlfrag.TextArray(setting.AllowlistText())).Error; err != nil {
			return fmt.Errorf("write the webhook private-address setting: %w", err)
		}
		state := func(setting destination.PrivateAddresses) map[string]any {
			return map[string]any{"block_private_addresses": setting.Block, "allowlist": setting.AllowlistText()}
		}
		return RecordOperatorAudit(tx, operator, "webhook_private_addresses.configure", "webhook_private_addresses",
			"every endpoint", state(before), state(setting))
	})
}

// Named as the API's other doors name a key, so a leaked key's changes to endpoints are found by it.
func auditWebhookEndpoint(
	tx *gorm.DB, keyID, action string, endpointID uuid.UUID, before, after map[string]any,
) error {
	return RecordOperatorAudit(tx, "operator:"+keyID, action, "webhook_endpoint", endpointID.String(), before, after)
}

// A door's audit row, written in its own transaction; operator is "operator:" and the calling key.
func RecordOperatorAudit(tx *gorm.DB, operator, action, targetType, targetID string, before, after map[string]any) error {
	var states [2]any
	for index, state := range [2]map[string]any{before, after} {
		if state == nil {
			continue
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return fmt.Errorf("encode the audit row of %s: %w", action, err)
		}
		states[index] = string(encoded)
	}
	requestID, sourceIP, userAgent := reqctx.AuditSource(tx.Statement.Context)
	if err := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, before_state, after_state,
			request_id, source_ip, user_agent, occurred_at
		) VALUES (?, ?, ?, ?, ?, ?, ?::jsonb, ?::jsonb, ?, ?::inet, ?, clock_timestamp())
	`, uuid.New(), models.AuditActorTypeAdminUser, operator, action, targetType, targetID,
		states[0], states[1], requestID, sourceIP, userAgent).Error; err != nil {
		return fmt.Errorf("record the audit row of %s: %w", action, err)
	}
	return nil
}

const webhookEndpointColumns = `id, url, description, secret_version,
	status, to_json(events)::text AS events, created_at, updated_at`

func loadWebhookEndpoint(tx *gorm.DB, endpointID uuid.UUID) (*WebhookEndpointRecord, error) {
	var records []WebhookEndpointRecord
	if err := tx.Table("webhook_endpoints").
		Select(webhookEndpointColumns).
		Where("id = ?", endpointID).
		Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("load webhook endpoint: %w", err)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: webhook endpoint", ErrExternalAPINotFound)
	}
	return &records[0], nil
}

// The active endpoint at the URL. Locked so a concurrent registration of the URL waits and reads this one's change;
// NO KEY UPDATE, as delivery's foreign keys take FOR KEY SHARE.
func loadWebhookEndpointByURL(tx *gorm.DB, endpointURL string) (*WebhookEndpointRecord, error) {
	var records []WebhookEndpointRecord
	if err := tx.Raw(`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints WHERE url = ? AND status = 'active'
		FOR NO KEY UPDATE`, endpointURL).
		Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("load webhook endpoint by url: %w", err)
	}
	if len(records) == 0 {
		return nil, nil
	}
	return &records[0], nil
}

// RFC 1123: a host name's last label is never all digits; WHATWG reads such a host, 0x forms too, as an IPv4 address.
var numericHostLabel = regexp.MustCompile(`^(?:[0-9]+|0x[0-9a-f]*)$`)

// Spellings RFC 3986 calls equal register one endpoint, so canonical is what is stored and looked up. Its errors are
// sentences about the url field.
func normalizeWebhookURL(raw string, admits func(netip.Addr) bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", errors.New("url is required and must be at most 2048 characters")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("url is not parseable")
	}
	// Plain http is the integrator's choice: the signature still proves the body, which crosses in clear text.
	defaultPort, known := map[string]int{"https": 443, "http": 80}[parsed.Scheme]
	if !known {
		return "", errors.New("url must use http or https")
	}
	if parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", errors.New("url must have a host and carry no credentials or fragment")
	}
	// net/http dials the IDNA form of any other host, which can be an address the check below never saw.
	if strings.ContainsFunc(parsed.Hostname(), func(r rune) bool { return r > unicode.MaxASCII }) {
		return "", errors.New("url host must be ASCII; write an internationalized name in its xn-- form")
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if address, err := netip.ParseAddr(host); err == nil {
		// The dialer refuses what the private-address setting does not admit; refused here, it takes no endpoint slot.
		if address.Zone() != "" || !admits(address) {
			return "", errors.New("url must name a public address, or a private one the operator allows")
		}
		if host = address.String(); address.Is6() {
			host = "[" + host + "]"
		}
	} else if labels := strings.Split(host, "."); slices.Contains(labels, "") ||
		numericHostLabel.MatchString(labels[len(labels)-1]) {
		return "", errors.New("url host is not a valid name or address")
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return "", errors.New("url port must be 1 to 65535")
		}
		if number != defaultPort {
			host += ":" + strconv.Itoa(number)
		}
	}
	path, pathErr := canonicalEscapes(parsed.EscapedPath())
	query, queryErr := canonicalEscapes(parsed.RawQuery)
	if pathErr != nil || queryErr != nil {
		return "", errors.New("url holds a malformed percent escape")
	}
	if path == "" {
		path = "/"
	}
	// Removing them would also merge paths RFC 3986 keeps apart; no endpoint needs one.
	if slices.ContainsFunc(strings.Split(path, "/"), func(segment string) bool {
		return segment == "." || segment == ".."
	}) {
		return "", errors.New("url path must hold no . or .. segment")
	}
	canonical := parsed.Scheme + "://" + host + path
	if query != "" {
		canonical += "?" + query
	}
	if len(canonical) > 2048 {
		return "", errors.New("url is required and must be at most 2048 characters")
	}
	if strings.ContainsFunc(canonical, unicode.IsSpace) {
		return "", errors.New("url host holds a space")
	}
	return canonical, nil
}

// RFC 3986 6.2.2: an escaped unreserved character is that character, escapes are upper case, and a byte no URL may
// hold raw is escaped.
func canonicalEscapes(text string) (string, error) {
	var out strings.Builder
	for index := 0; index < len(text); index++ {
		character := text[index]
		if character == '%' {
			if index+2 >= len(text) {
				return "", errors.New("truncated percent escape")
			}
			value, err := strconv.ParseUint(text[index+1:index+3], 16, 8)
			if err != nil {
				return "", err
			}
			index += 2
			if character = byte(value); urlUnreserved(character) {
				out.WriteByte(character)
			} else {
				fmt.Fprintf(&out, "%%%02X", character)
			}
			continue
		}
		if urlUnreserved(character) || strings.IndexByte("!$&'()*+,;=:@/?", character) >= 0 {
			out.WriteByte(character)
		} else {
			fmt.Fprintf(&out, "%%%02X", character)
		}
	}
	return out.String(), nil
}

func urlUnreserved(character byte) bool {
	return 'a' <= character && character <= 'z' || 'A' <= character && character <= 'Z' ||
		'0' <= character && character <= '9' || strings.IndexByte("-._~", character) >= 0
}

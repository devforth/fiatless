package webhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// Response bodies are read only far enough to drain the connection; they are
	// never stored or logged.
	maxDrainedResponse = 4 << 10

	fanOutBatchSize = 100
)

var ErrInvalidWorker = errors.New("invalid webhook worker")

// Envelope is the JSON body an integrator receives. It carries safe event
// identity only: no signer material, no signed transaction bytes, no internal
// lease or attempt state.
type Envelope struct {
	ID            uuid.UUID       `json:"id"`
	Type          string          `json:"type"`
	AggregateType string          `json:"aggregate_type"`
	AggregateID   string          `json:"aggregate_id"`
	SchemaVersion int             `json:"schema_version"`
	OccurredAt    time.Time       `json:"occurred_at"`
	Data          json.RawMessage `json:"data"`
}

// Worker delivers one webhook per invocation. It is safe to run on several
// replicas: every attempt is leased and fenced in the database.
type Worker struct {
	store   *Store
	signer  *Signer
	client  *http.Client
	owner   string
	lease   time.Duration
	timeout time.Duration
}

type WorkerConfig struct {
	Owner          string
	LeaseDuration  time.Duration
	RequestTimeout time.Duration
}

// NewWorker requires a client whose transport refuses private address space, so
// a registered endpoint can never be used to reach internal services.
func NewWorker(
	store *Store,
	signer *Signer,
	client *http.Client,
	config WorkerConfig,
) (*Worker, error) {
	if store == nil || signer == nil || client == nil ||
		len(config.Owner) > 255 ||
		config.LeaseDuration <= 0 || config.LeaseDuration > maxLeaseDuration ||
		config.RequestTimeout <= 0 ||
		config.RequestTimeout >= config.LeaseDuration {
		return nil, ErrInvalidWorker
	}
	// Two replicas must never share a lease owner, so an unset owner becomes a
	// per-process identity rather than a shared constant.
	owner := strings.TrimSpace(config.Owner)
	if owner == "" {
		hostname, err := os.Hostname()
		if err != nil || strings.TrimSpace(hostname) == "" {
			hostname = "fiatless"
		}
		owner = hostname + ":" + uuid.NewString()
	}
	if len(owner) > 255 {
		return nil, ErrInvalidWorker
	}
	return &Worker{
		store: store, signer: signer, client: client,
		owner: owner, lease: config.LeaseDuration,
		timeout: config.RequestTimeout,
	}, nil
}

// ProcessNext publishes any pending outbox events and delivers one webhook. It
// returns nil when there is nothing to do.
func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	if _, err := w.store.FanOut(ctx, fanOutBatchSize); err != nil {
		return err
	}

	claim, err := w.store.ClaimNext(ctx, w.owner, w.lease)
	if errors.Is(err, ErrNoDelivery) {
		return nil
	}
	if err != nil {
		return err
	}

	body, err := envelopeBody(*claim)
	if err != nil {
		// A malformed stored payload can never be delivered; burn the attempt
		// rather than retrying an impossible request forever.
		return w.store.MarkAttemptFailed(ctx, *claim, 0, "envelope_encode_failed")
	}

	signedAt := time.Now().UTC()
	signature, err := w.signer.Sign(
		claim.EndpointID, claim.SecretVersion, signedAt, body,
	)
	if err != nil {
		return w.store.MarkAttemptFailed(ctx, *claim, 0, "signature_unavailable")
	}

	statusCode, deliverErr := w.deliver(ctx, *claim, body, signature)
	switch {
	case deliverErr != nil:
		return w.store.MarkAttemptFailed(ctx, *claim, statusCode, "endpoint_unreachable")
	case statusCode >= 200 && statusCode < 300:
		return w.store.MarkDelivered(ctx, *claim, statusCode)
	case statusCode == http.StatusGone:
		// The endpoint states it is permanently gone; stop wasting attempts.
		//
		// This previously passed claim.MaxAttempts where the STATUS CODE
		// belongs — out of the 100–599 range, so nothing was recorded — while
		// the terminal decision kept reading the attempt count, so the first
		// 410 was retried despite the comment above. Dead-lettering has to be
		// an explicit store operation, not a smuggled argument.
		return w.store.MarkPermanentlyFailed(ctx, *claim, statusCode, "endpoint_gone")
	default:
		return w.store.MarkAttemptFailed(ctx, *claim, statusCode, "endpoint_rejected")
	}
}

func (w *Worker) deliver(
	ctx context.Context,
	claim Claim,
	body []byte,
	signature string,
) (int, error) {
	requestContext, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(
		requestContext, http.MethodPost, claim.URL, bytes.NewReader(body),
	)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(SignatureHeader, signature)
	request.Header.Set("X-Fiatless-Event-Id", claim.EventID.String())
	request.Header.Set("X-Fiatless-Event-Type", claim.EventType)
	request.Header.Set("X-Fiatless-Delivery-Id", claim.DeliveryID.String())
	request.Header.Set("X-Fiatless-Attempt", fmt.Sprint(claim.AttemptCount))
	request.Header.Set("User-Agent", "fiatless-webhooks/1")

	response, err := w.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.CopyN(io.Discard, response.Body, maxDrainedResponse)
	return response.StatusCode, nil
}

func envelopeBody(claim Claim) ([]byte, error) {
	payload := claim.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	if !json.Valid(payload) {
		return nil, errors.New("stored webhook payload is not valid JSON")
	}
	return json.Marshal(Envelope{
		ID:            claim.EventID,
		Type:          claim.EventType,
		AggregateType: claim.AggregateType,
		AggregateID:   claim.AggregateID,
		SchemaVersion: claim.SchemaVersion,
		OccurredAt:    claim.OccurredAt.UTC(),
		Data:          json.RawMessage(payload),
	})
}

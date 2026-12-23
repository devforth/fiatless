package ops

import (
	"context"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
)

type auditEntry struct {
	// admin_user when empty; the api's own startup records as system.
	ActorType  string
	Operator   string
	Action     string
	TargetType string
	TargetID   string
	Before     map[string]any
	After      map[string]any
	Metadata   map[string]any
}

func recordAudit(ctx context.Context, db *gorm.DB, entry auditEntry) error {
	_, err := recordAuditTx(db.WithContext(ctx), entry)
	return err
}

func recordAuditTx(tx *gorm.DB, entry auditEntry) (uuid.UUID, error) {
	id, _, err := recordAuditAt(tx, entry)
	return id, err
}

// The row's own time beside its id, for a door that answers when it acted.
func recordAuditAt(tx *gorm.DB, entry auditEntry) (uuid.UUID, time.Time, error) {
	actorType := models.AuditActorType(entry.ActorType)
	if actorType == "" {
		actorType = models.AuditActorTypeAdminUser
	}
	return repositories.RecordAudit(tx, actorType, entry.Operator, entry.Action, entry.TargetType, entry.TargetID,
		entry.Before, entry.After, entry.Metadata)
}

package app

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
)

// The money rules live in the database's functions, views and triggers: an api whose own are missing or another text
// there would run on rules it does not ship, so it does not start. One it does not ship is named and left.
func refuseForeignDefinitions(ctx context.Context, database *gorm.DB) error {
	shipped, err := migrate.Load(schemahead.Migrations)
	if err != nil {
		return fmt.Errorf("read the schema this binary ships: %w", err)
	}
	pool, err := database.DB()
	if err != nil {
		return err
	}
	drift, err := shipped.Check(ctx, pool)
	if err != nil {
		return fmt.Errorf("compare the database's functions, views and triggers with this binary's: %w", err)
	}
	if drift.Refuses() {
		return fmt.Errorf("the database's functions, views and triggers are not this binary's (%s): run this "+
			"release's fiatless migrate, which applies them, then start the api again", drift)
	}
	if len(drift.Unknown) > 0 {
		applog.L().Warn("the database holds functions, views or triggers this binary does not ship",
			"definitions", drift.Unknown)
	}
	return nil
}

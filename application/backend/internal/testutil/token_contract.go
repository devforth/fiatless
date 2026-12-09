package testutil

import (
	"context"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

// A token contract that reports these decimals, for tests that list a token without a node.
type TokenContract struct{ Decimals int }

func (c TokenContract) Describe(_ context.Context, contract string) (tokenmeta.Description, error) {
	return tokenmeta.Description{Contract: contract, Decimals: c.Decimals}, nil
}

// The CLI's token readers, answering for every network.
func (c TokenContract) Readers(context.Context, uuid.UUID) (tokenmeta.Describer, func(), error) {
	return c, func() {}, nil
}

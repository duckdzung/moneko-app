package main

import (
	"context"
	"errors"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/adapters/postgres"
	"github.com/duckdzung/moneko-app/backend/internal/auth"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
)

// authStore translates adapter outcomes into the auth port's vocabulary.
type authStore struct{ *postgres.AuthStore }

var _ auth.Store = authStore{}

func (s authStore) Provision(ctx context.Context, username, passwordHash, businessDay string, catalog []domain.Category) (string, string, error) {
	accountID, ledgerID, err := s.AuthStore.Provision(ctx, username, passwordHash, businessDay, catalog)
	if errors.Is(err, postgres.ErrUsernameTaken) {
		return "", "", auth.ErrUsernameTaken
	}
	return accountID, ledgerID, err
}

func (s authStore) Credential(ctx context.Context, username string) (string, string, string, error) {
	accountID, passwordHash, ledgerID, err := s.AuthStore.Credential(ctx, username)
	if errors.Is(err, postgres.ErrUnknownUser) {
		return "", "", "", auth.ErrUnknownUser
	}
	return accountID, passwordHash, ledgerID, err
}

func (s authStore) Session(ctx context.Context, digest []byte, now time.Time) (string, string, error) {
	accountID, ledgerID, err := s.AuthStore.Session(ctx, digest, now)
	if errors.Is(err, postgres.ErrSessionInvalid) {
		return "", "", auth.ErrSessionInvalid
	}
	return accountID, ledgerID, err
}

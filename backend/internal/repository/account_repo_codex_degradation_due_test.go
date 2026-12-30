package repository

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestAccountRepositoryListDueCodexAutoDegradationCheckAccountsByModeFiltersNonRateLimitedAndPools(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	now := time.Date(2026, time.December, 30, 12, 0, 0, 0, time.UTC)
	var capturedSQL string
	mock.ExpectQuery("WITH classified AS").
		WithArgs(now, 8, true, false).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	repo := newAccountRepositoryWithSQL(nil, captureQuerySQL{db: db, captured: &capturedSQL}, nil)

	accounts, err := repo.ListDueCodexAutoDegradationCheckAccountsByMode(context.Background(), now, 8, true, false)

	require.NoError(t, err)
	require.Empty(t, accounts)
	normalized := normalizeSQLWhitespace(capturedSQL)
	require.Contains(t, normalized, "deleted_at IS NULL")
	require.Contains(t, normalized, "status = 'active'")
	require.Contains(t, normalized, "platform = 'openai'")
	require.Contains(t, normalized, "type IN ('oauth', 'setup-token')")
	require.Contains(t, normalized, "parent_account_id IS NULL")
	require.Contains(t, normalized, "schedulable IS TRUE")
	require.Contains(t, normalized, "rate_limit_reset_at IS NULL OR rate_limit_reset_at <= $1")
	require.Contains(t, normalized, "overload_until IS NULL OR overload_until <= $1")
	require.Contains(t, normalized, "auto_degradation_check|passive_degradation_check")
	require.Contains(t, normalized, "CASE WHEN is_degradation_blocked THEN 0 ELSE 1 END ASC")
	require.Contains(t, normalized, "LIMIT $2")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAccountRepositoryListDueCodexAutoDegradationCheckAccountsSkipsWhenBothPoolsDisabled(t *testing.T) {
	repo := newAccountRepositoryWithSQL(nil, nil, nil)

	accounts, err := repo.ListDueCodexAutoDegradationCheckAccountsByMode(context.Background(), time.Now(), 8, false, false)
	require.NoError(t, err)
	require.Empty(t, accounts)
}

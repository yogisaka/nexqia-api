// internal/session/purge.go
// Periodic cleanup of core.refresh_token (spec 2026-09-15-session-refresh-token R6).
package session

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// RefreshTokenPurgeInterval is how often the purge worker wakes up.
	RefreshTokenPurgeInterval = 6 * time.Hour
	// refreshTokenPurgeBatch caps rows deleted per statement (spec R6.2).
	refreshTokenPurgeBatch = 10000
)

// RunRefreshTokenPurgeWorker deletes long-expired refresh-token rows every
// RefreshTokenPurgeInterval until ctx is done. core.refresh_token is
// RLS-protected and this worker holds no tenant GUC, so the DELETE runs inside
// the SECURITY DEFINER function core.purge_expired_refresh_tokens (migration
// 000138). A failed purge is logged and never stops the worker (pattern
// RunCredentialCheckWorker).
func RunRefreshTokenPurgeWorker(ctx context.Context, pool *pgxpool.Pool) {
	ticker := time.NewTicker(RefreshTokenPurgeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := PurgeExpiredRefreshTokens(ctx, pool); err != nil {
			slog.Error("refresh token purge failed", "error", err)
		}
	}
}

// PurgeExpiredRefreshTokens runs one sweep: batched deletes until a batch
// returns fewer rows than the cap. Returns the total number of rows deleted.
func PurgeExpiredRefreshTokens(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	total := 0
	for {
		var deleted int
		if err := pool.QueryRow(ctx, "SELECT core.purge_expired_refresh_tokens($1)", refreshTokenPurgeBatch).Scan(&deleted); err != nil {
			return total, err
		}
		total += deleted
		if deleted < refreshTokenPurgeBatch {
			return total, nil
		}
	}
}

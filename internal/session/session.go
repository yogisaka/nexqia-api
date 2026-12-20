// internal/session/session.go
// Session/refresh-token model — see 2026-09-15-session-refresh-token-design.md.
package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/auth"
	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// Config carries the tunables from config.Config needed to issue/validate sessions.
type Config struct {
	JWTSecret      string
	AccessTokenTTL time.Duration
	IdleTimeout    time.Duration
	AbsoluteTTL    time.Duration
}

var (
	// ErrNoSession means the presented refresh token doesn't match any known row
	// (missing cookie, garbage value, or never issued).
	ErrNoSession = errors.New("no session")
	// ErrSessionRevoked means the refresh token was already rotated/revoked —
	// reusing it indicates possible theft (see spec §7-§8). The whole device's
	// session chain is revoked as a side effect of detecting this.
	ErrSessionRevoked = errors.New("session revoked")
	// ErrSessionExpired means idle-timeout or the absolute TTL was exceeded.
	ErrSessionExpired = errors.New("session expired")
	// ErrSessionMismatch means the presented refresh token belongs to a different user.
	ErrSessionMismatch = errors.New("session does not belong to caller")
	// ErrRoleNotAssigned means the role requested at POST /auth/switch-role is
	// not assigned to the user at the session's active merchant (spec
	// 2026-10-01-active-role-scope-design §3.3).
	ErrRoleNotAssigned = errors.New("role not assigned")
)

// Issued is what a caller (login/refresh/select-merchant handlers) hands back to
// the client: the access token for the response body and the raw refresh token
// for the Set-Cookie header. RefreshExpiresAt sets the cookie's Max-Age.
type Issued struct {
	AccessToken      string
	RefreshToken     string
	RefreshExpiresAt time.Time
	// ActiveRoleID is the role stored on the refresh-token row and embedded
	// as the "rid" claim in AccessToken (spec 2026-10-01-active-role-scope-design
	// §3.1-§3.3) — invalid (NULL) when the user has no role at the merchant.
	ActiveRoleID pgtype.UUID
	// AccessTokenTTL is the TTL actually used for the access token — after
	// clamping to the session's remaining absolute expiry (spec R2.4).
	AccessTokenTTL time.Duration
	// SessionID is the id of the new core.refresh_token row (used for
	// session-event trails, plan-02).
	SessionID pgtype.UUID
}

func generateRawToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// IssueParams identifies the principal and device a new session is issued for.
type IssueParams struct {
	UserID       pgtype.UUID
	CompanyID    pgtype.UUID
	MerchantID   pgtype.UUID
	ActiveRoleID pgtype.UUID
	Username     string
	DeviceID     string
	DeviceLabel  string
	IP           netip.Addr
	// ExpiresAt overrides the session's absolute expiry when non-nil (R2.1):
	// rotation reuses the original row's expires_at so a session cannot be
	// extended by refreshing. nil → now + cfg.AbsoluteTTL (login/register).
	ExpiresAt *time.Time
}

// Issue creates a new refresh-token row and access token — called by LoginHandler
// (and /auth/select-merchant) once the active merchant is known (spec §3a).
// Caller is responsible for the device-limit check (spec §6) before calling this.
func Issue(ctx context.Context, q *sqlcgen.Queries, cfg Config, p IssueParams) (Issued, error) {
	raw, err := generateRawToken()
	if err != nil {
		return Issued{}, err
	}
	now := time.Now()
	expiresAt := now.Add(cfg.AbsoluteTTL)
	if p.ExpiresAt != nil {
		expiresAt = *p.ExpiresAt
	}
	// Active role resolution (spec 2026-10-01-active-role-scope-design §3.2):
	// the caller's candidate is kept only if it is still assigned at this
	// merchant; otherwise fall back to the default (first assigned, non-deleted
	// role by name). NULL default ⇒ session runs without a role (rid empty).
	activeRoleID := p.ActiveRoleID
	if activeRoleID.Valid {
		assigned, err := q.UserRoleAssigned(ctx, sqlcgen.UserRoleAssignedParams{
			UserID: p.UserID, MerchantID: p.MerchantID, RoleID: activeRoleID,
		})
		if err != nil {
			return Issued{}, err
		}
		if !assigned {
			activeRoleID.Valid = false
		}
	}
	if !activeRoleID.Valid {
		def, err := q.DefaultUserRole(ctx, sqlcgen.DefaultUserRoleParams{
			UserID: p.UserID, MerchantID: p.MerchantID,
		})
		if err != nil {
			return Issued{}, err
		}
		activeRoleID = def
	}
	row, err := q.CreateRefreshToken(ctx, sqlcgen.CreateRefreshTokenParams{
		UserID:       p.UserID,
		CompanyID:    p.CompanyID,
		MerchantID:   p.MerchantID,
		DeviceID:     p.DeviceID,
		DeviceLabel:  p.DeviceLabel,
		TokenHash:    hashToken(raw),
		ExpiresAt:    pgtype.Timestamptz{Time: expiresAt, Valid: true},
		CreatedIp:    p.IP,
		ActiveRoleID: activeRoleID,
	})
	if err != nil {
		return Issued{}, err
	}
	// R2.4: a rotated access token never outlives the session's absolute expiry.
	accessTokenTTL := cfg.AccessTokenTTL
	if remaining := expiresAt.Sub(now); remaining < accessTokenTTL {
		accessTokenTTL = remaining
	}
	accessToken, err := auth.GenerateToken(cfg.JWTSecret, p.UserID.String(), p.CompanyID.String(), p.MerchantID.String(), activeRoleID.String(), p.Username, p.DeviceID, accessTokenTTL)
	if err != nil {
		return Issued{}, err
	}
	return Issued{AccessToken: accessToken, RefreshToken: raw, RefreshExpiresAt: row.ExpiresAt.Time, ActiveRoleID: activeRoleID, AccessTokenTTL: accessTokenTTL, SessionID: row.ID}, nil
}

// ipPtr maps an invalid address to NULL (nil) for the inet column.
func ipPtr(ip netip.Addr) *netip.Addr {
	if !ip.IsValid() {
		return nil
	}
	return &ip
}

// AuthEvent is one core.auth_event row (spec R10). It never carries a token,
// hash, password, cookie or patient data: Detail holds short reason codes only.
type AuthEvent struct {
	CompanyID pgtype.UUID
	UserID    pgtype.UUID // invalid ⇒ NULL (user not known)
	EventType string
	SessionID pgtype.UUID
	DeviceID  string            // "" ⇒ NULL
	ClientIP  netip.Addr        // invalid ⇒ NULL
	Detail    map[string]string // nil/empty ⇒ {}
}

// RecordAuthEvent inserts one session-lifecycle event.
func RecordAuthEvent(ctx context.Context, q *sqlcgen.Queries, e AuthEvent) error {
	detail := []byte("{}")
	if len(e.Detail) > 0 {
		b, err := json.Marshal(e.Detail)
		if err != nil {
			return err
		}
		detail = b
	}
	return q.CreateAuthEvent(ctx, sqlcgen.CreateAuthEventParams{
		CompanyID: e.CompanyID,
		UserID:    e.UserID,
		EventType: e.EventType,
		SessionID: e.SessionID,
		DeviceID:  pgtype.Text{String: e.DeviceID, Valid: e.DeviceID != ""},
		ClientIp:  ipPtr(e.ClientIP),
		Detail:    detail,
	})
}

// SessionRef identifies the refresh-token row a logout revoked, so the handler
// can record the event (spec R10).
type SessionRef struct {
	UserID    pgtype.UUID
	CompanyID pgtype.UUID
	SessionID pgtype.UUID
	DeviceID  string
}

// lockRefreshRow loads the refresh-token row for rawToken with a row lock held
// until the request transaction ends (spec R1.1), then applies the reuse and
// idle/absolute guards (spec R1.3, R2.2) with their revocation side effects.
// Used by Refresh, SwitchMerchant and SwitchRole so all three share one guard.
func lockRefreshRow(ctx context.Context, q *sqlcgen.Queries, cfg Config, rawToken string, ip netip.Addr) (sqlcgen.CoreRefreshToken, error) {
	row, err := q.GetRefreshTokenByHash(ctx, hashToken(rawToken))
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.CoreRefreshToken{}, ErrNoSession
	}
	if err != nil {
		return sqlcgen.CoreRefreshToken{}, err
	}
	if row.RevokedAt.Valid {
		// Reuse of an already-rotated token: revoke the whole device chain.
		_ = q.RevokeAllRefreshTokensForDevice(ctx, sqlcgen.RevokeAllRefreshTokensForDeviceParams{
			UserID: row.UserID, DeviceID: row.DeviceID,
		})
		_ = RecordAuthEvent(ctx, q, AuthEvent{
			CompanyID: row.CompanyID, UserID: row.UserID, EventType: "refresh_reuse",
			SessionID: row.ID, DeviceID: row.DeviceID, ClientIP: ip,
		})
		return sqlcgen.CoreRefreshToken{}, ErrSessionRevoked
	}
	now := time.Now()
	if now.Sub(row.LastUsedAt.Time) > cfg.IdleTimeout || now.After(row.ExpiresAt.Time) {
		_, _ = q.RevokeRefreshTokenIfActive(ctx, row.ID)
		reason := "absolute"
		if now.Sub(row.LastUsedAt.Time) > cfg.IdleTimeout {
			reason = "idle"
		}
		_ = RecordAuthEvent(ctx, q, AuthEvent{
			CompanyID: row.CompanyID, UserID: row.UserID, EventType: "session_expired",
			SessionID: row.ID, DeviceID: row.DeviceID, ClientIP: ip,
			Detail: map[string]string{"reason": reason},
		})
		return sqlcgen.CoreRefreshToken{}, ErrSessionExpired
	}
	return row, nil
}

// Refresh validates the presented raw refresh token and, if valid, rotates it:
// the old row is revoked and a new one (same device_id/merchant_id) replaces it.
// See spec §7 for the full decision table this function implements. Looks up the
// principal's username itself (from the row's user_id) — the caller only has an
// opaque token at this point, not an already-known identity.
func Refresh(ctx context.Context, q *sqlcgen.Queries, cfg Config, rawToken string, ip netip.Addr) (Issued, error) {
	row, err := lockRefreshRow(ctx, q, cfg, rawToken, ip)
	if err != nil {
		return Issued{}, err
	}
	user, err := q.GetAppUserByID(ctx, row.UserID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Issued{}, err
	}
	if errors.Is(err, pgx.ErrNoRows) || !user.IsActive {
		// R4.1: a deleted or deactivated account loses every active session —
		// 401, never 500 (spec C4).
		if rerr := q.RevokeAllRefreshTokensForUserExcept(ctx, sqlcgen.RevokeAllRefreshTokensForUserExceptParams{
			UserID: row.UserID, TokenHash: "",
		}); rerr != nil {
			return Issued{}, rerr
		}
		reason := "user_inactive"
		if errors.Is(err, pgx.ErrNoRows) {
			reason = "user_deleted"
		}
		_ = RecordAuthEvent(ctx, q, AuthEvent{
			CompanyID: row.CompanyID, UserID: row.UserID, EventType: "session_expired",
			SessionID: row.ID, DeviceID: row.DeviceID, ClientIP: ip,
			Detail: map[string]string{"reason": reason},
		})
		return Issued{}, ErrSessionExpired
	}
	// Rotation is verified: exactly one row may flip, and we hold its lock.
	revoked, err := q.RevokeRefreshTokenIfActive(ctx, row.ID)
	if err != nil {
		return Issued{}, err
	}
	if revoked == 0 {
		_ = q.RevokeAllRefreshTokensForDevice(ctx, sqlcgen.RevokeAllRefreshTokensForDeviceParams{
			UserID: row.UserID, DeviceID: row.DeviceID,
		})
		return Issued{}, ErrSessionRevoked
	}
	return Issue(ctx, q, cfg, IssueParams{
		UserID: row.UserID, CompanyID: row.CompanyID, MerchantID: row.MerchantID,
		ActiveRoleID: row.ActiveRoleID, ExpiresAt: &row.ExpiresAt.Time,
		Username: user.Username, DeviceID: row.DeviceID, DeviceLabel: row.DeviceLabel, IP: ip,
	})
}

// SwitchMerchant changes the active merchant on the session identified by rawToken
// (the refresh-token cookie) without rotating the refresh token itself — only the
// access token is reissued. The session's active role resets to the default role
// at the NEW merchant (first assigned, non-deleted role by name — spec
// 2026-10-01-active-role-scope-design §3.3): a role assignment from the old
// merchant must never leak into the new one. Caller (POST /auth/switch-merchant
// handler) must validate newMerchantID against core.user_merchant_role before
// calling this (spec §3a); this function only checks that the session belongs to
// userID. Returns the new access token and the resolved active role.
func SwitchMerchant(ctx context.Context, q *sqlcgen.Queries, cfg Config, rawToken string, userID, newMerchantID pgtype.UUID, ip netip.Addr) (string, pgtype.UUID, error) {
	row, err := lockRefreshRow(ctx, q, cfg, rawToken, ip)
	if err != nil {
		return "", pgtype.UUID{}, err
	}
	if row.UserID != userID {
		return "", pgtype.UUID{}, ErrSessionMismatch
	}
	if err := q.UpdateRefreshTokenMerchant(ctx, sqlcgen.UpdateRefreshTokenMerchantParams{
		ID: row.ID, MerchantID: newMerchantID,
	}); err != nil {
		return "", pgtype.UUID{}, err
	}
	user, err := q.GetAppUserByID(ctx, userID)
	if err != nil {
		return "", pgtype.UUID{}, err
	}
	activeRoleID, err := q.DefaultUserRole(ctx, sqlcgen.DefaultUserRoleParams{
		UserID: userID, MerchantID: newMerchantID,
	})
	if err != nil {
		return "", pgtype.UUID{}, err
	}
	if err := q.UpdateRefreshTokenActiveRole(ctx, sqlcgen.UpdateRefreshTokenActiveRoleParams{
		ID: row.ID, ActiveRoleID: activeRoleID,
	}); err != nil {
		return "", pgtype.UUID{}, err
	}
	token, err := auth.GenerateToken(cfg.JWTSecret, userID.String(), row.CompanyID.String(), newMerchantID.String(), activeRoleID.String(), user.Username, row.DeviceID, cfg.AccessTokenTTL)
	if err != nil {
		return "", pgtype.UUID{}, err
	}
	return token, activeRoleID, nil
}

// SwitchRole changes the active role (but not the merchant) on the session
// identified by rawToken without rotating the refresh token — only the access
// token is reissued (spec 2026-10-01-active-role-scope-design §3.3). The role
// must already be assigned to userID at the session's current merchant
// (ErrRoleNotAssigned otherwise); the refresh-token row's active_role_id is
// updated so /auth/refresh keeps the chosen role.
func SwitchRole(ctx context.Context, q *sqlcgen.Queries, cfg Config, rawToken string, userID, roleID pgtype.UUID, ip netip.Addr) (string, error) {
	row, err := lockRefreshRow(ctx, q, cfg, rawToken, ip)
	if err != nil {
		return "", err
	}
	if row.UserID != userID {
		return "", ErrSessionMismatch
	}
	assigned, err := q.UserRoleAssigned(ctx, sqlcgen.UserRoleAssignedParams{
		UserID: userID, MerchantID: row.MerchantID, RoleID: roleID,
	})
	if err != nil {
		return "", err
	}
	if !assigned {
		return "", ErrRoleNotAssigned
	}
	if err := q.UpdateRefreshTokenActiveRole(ctx, sqlcgen.UpdateRefreshTokenActiveRoleParams{
		ID: row.ID, ActiveRoleID: roleID,
	}); err != nil {
		return "", err
	}
	user, err := q.GetAppUserByID(ctx, userID)
	if err != nil {
		return "", err
	}
	return auth.GenerateToken(cfg.JWTSecret, userID.String(), row.CompanyID.String(), row.MerchantID.String(), roleID.String(), user.Username, row.DeviceID, cfg.AccessTokenTTL)
}

// MerchantOption is one entry of the merchant list shown at login when a user
// belongs to more than one merchant (spec §3a).
type MerchantOption struct {
	ID   pgtype.UUID `json:"id"`
	Name string      `json:"name"`
}

// ListUserMerchants calls core.list_user_merchants (migrations/000015), a
// SECURITY DEFINER function that deliberately bypasses user_merchant_role's
// merchant-scoped RLS to enumerate every merchant a user belongs to — sqlc
// can't type a RETURNS TABLE function call reliably, so this is a raw query.
func ListUserMerchants(ctx context.Context, tx pgx.Tx, userID pgtype.UUID) ([]MerchantOption, error) {
	rows, err := tx.Query(ctx, "SELECT id, name FROM core.list_user_merchants($1) ORDER BY name", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MerchantOption
	for rows.Next() {
		var m MerchantOption
		if err := rows.Scan(&m.ID, &m.Name); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MerchantIsAssigned reports whether merchantID is one of userID's assigned merchants.
// Deliberately goes through ListUserMerchants (RLS-bypassing) rather than a direct
// user_merchant_role query — such a query is scoped to whichever merchant is
// currently active in the session and would wrongly return false for every other
// merchant, including the one a user is trying to select or switch to (spec §3a).
func MerchantIsAssigned(ctx context.Context, tx pgx.Tx, userID, merchantID pgtype.UUID) (bool, error) {
	merchants, err := ListUserMerchants(ctx, tx, userID)
	if err != nil {
		return false, err
	}
	for _, m := range merchants {
		if m.ID == merchantID {
			return true, nil
		}
	}
	return false, nil
}

// RevokeAllExceptCurrent revokes every active refresh-token row for userID except
// the one identified by currentRawToken (if any) — used by the MFA-disable flow
// (2026-09-15-totp-2fa-design.md §8) to cut off other
// devices/sessions as a defense-in-depth measure without logging the caller out
// of the request they're currently making. An empty currentRawToken (no refresh
// cookie on this request) revokes every active session.
func RevokeAllExceptCurrent(ctx context.Context, q *sqlcgen.Queries, userID pgtype.UUID, currentRawToken string) error {
	var exceptHash string
	if currentRawToken != "" {
		exceptHash = hashToken(currentRawToken)
	}
	return q.RevokeAllRefreshTokensForUserExcept(ctx, sqlcgen.RevokeAllRefreshTokensForUserExceptParams{
		UserID:    userID,
		TokenHash: exceptHash,
	})
}

// RevokeByRawToken logs out the device that presented rawToken — used by
// LogoutHandler. ok is false when there was no active row left to revoke.
func RevokeByRawToken(ctx context.Context, q *sqlcgen.Queries, rawToken string) (ref SessionRef, ok bool, err error) {
	row, err := q.GetRefreshTokenByHash(ctx, hashToken(rawToken))
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionRef{}, false, nil
	}
	if err != nil {
		return SessionRef{}, false, err
	}
	revoked, err := q.RevokeRefreshTokenIfActive(ctx, row.ID)
	if err != nil {
		return SessionRef{}, false, err
	}
	if revoked == 0 {
		return SessionRef{}, false, nil
	}
	return SessionRef{UserID: row.UserID, CompanyID: row.CompanyID, SessionID: row.ID, DeviceID: row.DeviceID}, true, nil
}

//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yogisaka/nexqia-api/internal/server"
)

// TestAuthRateLimit_RefreshAndLogoutPerIP — spec R12.1 (@AC-21): the per-IP
// sliding-window cap on /auth/refresh rejects the (max attempts + 1)-th
// refresh with 429 + Retry-After, while /auth/logout keeps its own bucket and
// still succeeds.
func TestAuthRateLimit_RefreshAndLogoutPerIP(t *testing.T) {
	ctx := context.Background()
	pool := newTestPostgresPool(t, ctx)
	redisClient := newTestRedisClient(t, ctx)
	cfg := testConfig()
	cfg.RateLimitRefreshMaxAttempts = 3
	cfg.RateLimitRefreshWindowSeconds = 60
	router := server.NewRouter(pool, redisClient, cfg)

	companyID, _, _, _, cookie := seedAccountOwner(t, ctx, pool, router, "ratelimit.owner", "081234090021")

	refresh := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
		req.Header.Set("X-Company-ID", companyID)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Three chained refreshes: each uses the rotated cookie from the previous
	// response, all inside the 60s window → all under the cap of 3.
	for i := 0; i < 3; i++ {
		rec := refresh(cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("refresh %d expected 200, got %d: %s", i+1, rec.Code, rec.Body.String())
		}
		cookie = cookieNamed(t, rec, "refresh_token")
	}

	// 4th refresh exceeds the cap → 429 with Retry-After and the exact body.
	rec := refresh(cookie)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th refresh expected 429, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatalf("429 response missing Retry-After header")
	}
	var errResp struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode 429 body: %v", err)
	}
	if errResp.Error != "too many requests, try again later" {
		t.Fatalf("429 body error = %q, want %q", errResp.Error, "too many requests, try again later")
	}

	// Logout uses a separate "logout:ip:" bucket — must not be blocked by the
	// exhausted refresh bucket.
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.Header.Set("X-Company-ID", companyID)
	logoutReq.AddCookie(cookie)
	logoutRec := httptest.NewRecorder()
	router.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout expected 200, got %d: %s", logoutRec.Code, logoutRec.Body.String())
	}
}

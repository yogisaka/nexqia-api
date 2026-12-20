// internal/server/ratelimit.go
package server

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/yogisaka/nexqia-api/internal/config"
	"github.com/yogisaka/nexqia-api/internal/ratelimit"
)

// RateLimitAPIMiddleware enforces a per-user_id token bucket on every protected
// route. Must run after AuthMiddleware (needs AuthUserID). Fails closed: if Redis
// is unreachable, the request is rejected with 503, not allowed through — see
// 2026-09-15-ratelimit-hardening-design.md §6.
func RateLimitAPIMiddleware(limiter *ratelimit.Limiter, cfg config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := "api:user:" + AuthUserID(c).String()
		result, err := limiter.AllowTokenBucket(c.Request.Context(), key, cfg.RateLimitAPIBurst, cfg.RateLimitAPITokensPerMinute)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily unavailable"})
			return
		}
		if !result.Allowed {
			c.Header("Retry-After", strconv.Itoa(int(result.RetryAfter.Seconds())))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests, try again later"})
			return
		}
		c.Next()
	}
}

// RateLimitDisplayMiddleware enforces a token bucket keyed per device
// ("display:<ip>:<board id>") on the unauthenticated display-board feed
// (spec 2026-10-01-c-queue-flow-display §6). Must be registered BEFORE the
// handler on the route (needs the :id path param). Fail-closed like the API
// limiter: Redis unreachable → 503.
func RateLimitDisplayMiddleware(limiter *ratelimit.Limiter, cfg config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := "display:" + c.ClientIP() + ":" + c.Param("id")
		result, err := limiter.AllowTokenBucket(c.Request.Context(), key, cfg.RateLimitDisplayPerMinute, cfg.RateLimitDisplayPerMinute)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily unavailable"})
			return
		}
		if !result.Allowed {
			c.Header("Retry-After", strconv.Itoa(int(result.RetryAfter.Seconds())))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests, try again later"})
			return
		}
		c.Next()
	}
}

// checkLoginRateLimit enforces sliding-window limits on both username and IP.
// Called from LoginHandler after parsing the request body (username is not known
// before that point) and before any password hash comparison — see spec §9 for
// why the cheap check must gate the expensive one. Writes the response itself
// and returns false on rejection; caller must return immediately in that case.
func checkLoginRateLimit(c *gin.Context, limiter *ratelimit.Limiter, cfg config.Config, username string) bool {
	keys := []string{
		"login:user:" + username,
		"login:ip:" + c.ClientIP(),
	}
	for _, key := range keys {
		result, err := limiter.AllowSlidingWindow(c.Request.Context(), key, cfg.RateLimitLoginMaxAttempts, cfg.RateLimitLoginWindowSeconds)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily unavailable"})
			return false
		}
		if !result.Allowed {
			c.Header("Retry-After", strconv.Itoa(int(result.RetryAfter.Seconds())))
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many login attempts, try again later"})
			return false
		}
	}
	return true
}

// checkRegisterRateLimit enforces a sliding-window limit per-IP only — no
// username exists yet before the request is processed (registration creates a
// brand-new account, spec §6). Stricter defaults than login since registering
// creates a company + account. Writes the response itself and returns false on
// rejection or Redis outage (fail-closed, same as checkLoginRateLimit).
func checkRegisterRateLimit(c *gin.Context, limiter *ratelimit.Limiter, cfg config.Config) bool {
	result, err := limiter.AllowSlidingWindow(c.Request.Context(), "register:ip:"+c.ClientIP(), cfg.RateLimitRegisterMaxAttempts, cfg.RateLimitRegisterWindowSeconds)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily unavailable"})
		return false
	}
	if !result.Allowed {
		c.Header("Retry-After", strconv.Itoa(int(result.RetryAfter.Seconds())))
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many registration attempts, try again later"})
		return false
	}
	return true
}

// checkRefreshRateLimit enforces a per-IP sliding-window limit on the two
// cookie-only session endpoints (spec R12.1) — they have no access token to
// key a bucket on and each one hits core.refresh_token. The cap is loose on
// purpose: one hospital often sits behind a single NAT address. Fail-closed
// like checkLoginRateLimit. kind is "refresh" or "logout" (separate buckets).
func checkRefreshRateLimit(c *gin.Context, limiter *ratelimit.Limiter, cfg config.Config, kind string) bool {
	result, err := limiter.AllowSlidingWindow(c.Request.Context(), kind+":ip:"+c.ClientIP(), cfg.RateLimitRefreshMaxAttempts, cfg.RateLimitRefreshWindowSeconds)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily unavailable"})
		return false
	}
	if !result.Allowed {
		c.Header("Retry-After", strconv.Itoa(int(result.RetryAfter.Seconds())))
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many requests, try again later"})
		return false
	}
	return true
}

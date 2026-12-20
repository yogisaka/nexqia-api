// internal/server/tenant_test.go — unit tests for CompanyOnlyMiddleware
// header validation (plan 2026-09-15-session-refresh-token Task 3, @AC-22).
package server_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/yogisaka/nexqia-api/internal/server"
)

func TestCompanyOnlyMiddleware_RejectsNonUUIDCompanyID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	c.Request.Header.Set("X-Company-ID", "not-a-uuid")

	server.CompanyOnlyMiddleware(nil)(c)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t, `{"error":"invalid X-Company-ID"}`, w.Body.String())
}

func TestCompanyOnlyMiddleware_RequiresHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)

	server.CompanyOnlyMiddleware(nil)(c)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t, `{"error":"X-Company-ID header is required"}`, w.Body.String())
}

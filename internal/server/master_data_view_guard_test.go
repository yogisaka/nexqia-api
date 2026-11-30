//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/yogisaka/nexqia-api/internal/auth"
)

// TestMasterDataViewGuard — a user with only the view permission
// (core.department.view / core.tariff.view / core.physician.view) can list
// master data (200), while a user with no permission gets 403
// "missing permission: <manage code>" (spec
// 2026-11-29-master-data-view-permission-design).
func TestMasterDataViewGuard(t *testing.T) {
	tests := []struct {
		name       string
		endpoint   string
		viewCode   string
		manageCode string
		setup      func(t *testing.T) *qeEnv
	}{
		{
			name:       "departments",
			endpoint:   "/departments",
			viewCode:   "core.department.view",
			manageCode: "core.department.manage",
			setup: func(t *testing.T) *qeEnv {
				t.Helper()
				env := payNewEnv(t, "guard.dept")
				status, out := qeRequest(t, env, http.MethodPost, "/api/v1/departments", map[string]any{
					"merchant_id": env.merchantID,
					"code":        "GUARD-DEPT",
					"name":        "Poli Guard",
				})
				if status != http.StatusCreated {
					t.Fatalf("create department = %d %v", status, out)
				}
				return env
			},
		},
		{
			name:       "payers",
			endpoint:   "/payers",
			viewCode:   "core.tariff.view",
			manageCode: "core.tariff.manage",
			setup: func(t *testing.T) *qeEnv {
				t.Helper()
				env := payNewEnv(t, "guard.payer")
				status, out := payCreatePayer(t, env, "GRD-1", "Penjamin Guard", "private_insurance", "")
				if status != http.StatusCreated {
					t.Fatalf("create payer = %d %v", status, out)
				}
				return env
			},
		},
		{
			name:       "physicians",
			endpoint:   "/physicians",
			viewCode:   "core.physician.view",
			manageCode: "core.physician.manage",
			setup: func(t *testing.T) *qeEnv {
				t.Helper()
				// Merchant baru tanpa physician — list boleh kosong.
				return payNewEnv(t, "guard.phys")
			},
		},
	}

	// guardSeedRestrictedUser seeds a role + user (no permissions unless
	// granted) at the env merchant, following TestPayer_RequiresPermission
	// (payer_plan_test.go).
	guardSeedRestrictedUser := func(t *testing.T, env *qeEnv, label string, permCodes ...string) string {
		t.Helper()
		ctx := context.Background()
		roleID := "7f7f7f7f-7f7f-7f7f-7f7f-" + label
		userID := "7e7e7e7e-7e7e-7e7e-7e7e-" + label
		if _, err := env.pool.Exec(ctx, "INSERT INTO core.role (id, company_id, name) VALUES ($1, $2, $3)", roleID, env.companyID, "Guard "+label); err != nil {
			t.Fatalf("seed role: %v", err)
		}
		passwordHash, err := testHasher().Hash(ctx, "correct-horse")
		if err != nil {
			t.Fatalf("hash password: %v", err)
		}
		if _, err := env.pool.Exec(ctx, "INSERT INTO core.app_user (id, company_id, username, password_hash, is_active) VALUES ($1, $2, $3, $4, true)", userID, env.companyID, "guard."+label, passwordHash); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if _, err := env.pool.Exec(ctx, "INSERT INTO core.user_merchant_role (user_id, merchant_id, role_id) VALUES ($1, $2, $3)", userID, env.merchantID, roleID); err != nil {
			t.Fatalf("seed user_merchant_role: %v", err)
		}
		for _, code := range permCodes {
			if _, err := env.pool.Exec(ctx, "INSERT INTO core.role_permission (role_id, permission_id) SELECT $1, id FROM core.permission WHERE code = $2", roleID, code); err != nil {
				t.Fatalf("grant %s: %v", code, err)
			}
		}
		token, err := auth.GenerateToken(testJWTSecret, userID, env.companyID, env.merchantID, "", "guard."+label, "guard-device-"+label, time.Hour)
		if err != nil {
			t.Fatalf("generate token: %v", err)
		}
		return token
	}

	for _, tt := range tests {
		t.Run(tt.name+"_view_only_200", func(t *testing.T) {
			env := tt.setup(t)
			token := guardSeedRestrictedUser(t, env, "feed00000000", tt.viewCode)
			status, out := qeRequestToken(t, env.router, http.MethodGet, "/api/v1/merchants/"+env.merchantID+tt.endpoint, token, env.companyID, env.merchantID, nil)
			if status != http.StatusOK {
				t.Fatalf("GET %s with %s = %d %v", tt.endpoint, tt.viewCode, status, out)
			}
			rows := payDataSlice(t, out)
			if tt.name != "physicians" && len(rows) < 1 {
				t.Fatalf("empty list with %s: %v", tt.viewCode, out)
			}
		})

		t.Run(tt.name+"_no_permission_403", func(t *testing.T) {
			env := tt.setup(t)
			token := guardSeedRestrictedUser(t, env, "face00000000")
			status, out := qeRequestToken(t, env.router, http.MethodGet, "/api/v1/merchants/"+env.merchantID+tt.endpoint, token, env.companyID, env.merchantID, nil)
			if status != http.StatusForbidden {
				t.Fatalf("GET %s without permission = %d %v", tt.endpoint, status, out)
			}
			wantErr := "missing permission: " + tt.manageCode
			if got, _ := out["error"].(string); got != wantErr {
				t.Fatalf("error = %q, want %q: %v", got, wantErr, out)
			}
		})
	}
}

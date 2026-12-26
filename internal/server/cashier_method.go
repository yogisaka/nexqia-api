package server

import "github.com/gin-gonic/gin"

// RegisterCashierMasterRoutes — metode pembayaran, alasan, bank, setting kasir (plan-01 Task 3–4).
func RegisterCashierMasterRoutes(rg *gin.RouterGroup) {
	registerCashierReasonRoutes(rg)
}

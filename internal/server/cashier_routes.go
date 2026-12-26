package server

import "github.com/gin-gonic/gin"

// RegisterCashierRoutes mendaftarkan seluruh route kasir (spec 2026-12-23-kasir-rajal-v1 §T.4).
func RegisterCashierRoutes(rg *gin.RouterGroup) {
	RegisterCashierMasterRoutes(rg)
	RegisterCashierPaymentRoutes(rg)
	RegisterCashierReceiptRoutes(rg)
	RegisterCashierSessionRoutes(rg)
	RegisterCashierRefundRoutes(rg)
	RegisterCashierReportRoutes(rg)
}

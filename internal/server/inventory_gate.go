// internal/server/inventory_gate.go
// Downstream is_consumable gate (plan 2026-12-05-barang-obat-fondasi-a-api
// Task 5, spec fondasi barang §5.3): new consumable-backed writes (kit,
// material request, material used) require is_consumable.
package server

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// requireConsumable writes a 400 and returns false when the item is not a
// consumable (BHP). Read-only — safe before the first DB write in the request
// transaction (>=400 auto-rolls back). Item is already loaded at every
// insertion point, hence no q parameter.
//
// TODO(farmasi): requirePrescribable (resep) menyusul bersama endpoint resep —
// spec Farmasi re-baseline.
func requireConsumable(c *gin.Context, item *sqlcgen.InventoryItem) bool {
	if !item.IsConsumable {
		c.JSON(http.StatusBadRequest, gin.H{"error": "item_not_consumable", "message": fmt.Sprintf("%s bukan BHP — aktifkan \"Bisa jadi BHP tindakan\" di Barang & Obat", item.Name)})
		return false
	}
	return true
}

// internal/server/material_request_core.go
// Auto material requests from procedure kits + gudang notifications (plan
// 2026-12-04-cppt-tindakan-revisi-api Task 2, spec
// 2026-12-04-cppt-tindakan-revisi-design §4.3, §13 K8/K16a): kit lines are
// grouped by origin location (drug → first merchant location with the
// 'pharmacy' function, everything else → first 'warehouse' location), one
// inventory.material_request per origin, one core.notification channel
// 'gudang' per request. A group whose origin location does not exist is
// skipped (no error) and reported via the returned skipped flag.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// procedureTakenRow is the slice of clinical.procedure_taken the helper
// needs; Task 3 builds it from sqlcgen.ClinicalProcedureTaken at the create
// call sites.
type procedureTakenRow struct {
	ID            pgtype.UUID
	CompanyID     pgtype.UUID
	MerchantID    pgtype.UUID
	AdmissionID   pgtype.UUID
	LocationID    pgtype.UUID
	ProcedureName string
}

// kitLineRow is one active kit line feeding a material request.
type kitLineRow struct {
	KitLineID pgtype.UUID
	ItemID    pgtype.UUID
	UnitID    pgtype.UUID
	Quantity  pgtype.Numeric
	ItemKind  string
}

// kitOriginFunction maps the inventory item kind to the merchant location
// function its stock comes from (spec §4.3: drug → pharmacy, else warehouse).
func kitOriginFunction(itemKind string) string {
	if itemKind == "drug" {
		return "pharmacy"
	}
	return "warehouse"
}

// firstLocationByFunction returns the first (sort_order, code) active
// merchant location carrying the function; pgtype.UUID{} (invalid) when the
// merchant has none.
func firstLocationByFunction(ctx context.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, fn string) (pgtype.UUID, error) {
	rows, err := q.ListLocationsByMerchantFunction(ctx, sqlcgen.ListLocationsByMerchantFunctionParams{
		MerchantID: merchantID, Column2: fn, Limit: 1,
	})
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("list %s locations: %w", fn, err)
	}
	if len(rows) == 0 {
		return pgtype.UUID{}, nil
	}
	return rows[0].ID, nil
}

// createMaterialRequestsForProcedure creates one material_request (plus lines
// and the gudang notification) per origin location. kit lines whose origin
// location is missing produce NO request: they are reported through the
// skipped return value (respons material_request_skipped) and the caller
// continues. All writes happen inside the caller's request transaction.
func createMaterialRequestsForProcedure(ctx context.Context, q *sqlcgen.Queries, p procedureTakenRow, kitLines []kitLineRow, actor pgtype.UUID) ([]pgtype.UUID, bool, error) {
	origins := map[string]pgtype.UUID{}
	byOrigin := map[string][]kitLineRow{}
	skipped := false
	for _, kl := range kitLines {
		fn := kitOriginFunction(kl.ItemKind)
		if _, seen := origins[fn]; !seen {
			loc, err := firstLocationByFunction(ctx, q, p.MerchantID, fn)
			if err != nil {
				return nil, false, err
			}
			origins[fn] = loc
		}
		if !origins[fn].Valid {
			skipped = true
			continue
		}
		byOrigin[fn] = append(byOrigin[fn], kl)
	}
	if len(byOrigin) == 0 {
		return nil, skipped, nil
	}

	// Notification message names the target location; resolve it once.
	targetName := ""
	if loc, err := q.GetLocationByID(ctx, p.LocationID); err == nil {
		targetName = loc.Name
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("load target location: %w", err)
	}

	ids := []pgtype.UUID{}
	for _, fn := range []string{"pharmacy", "warehouse"} {
		lines, ok := byOrigin[fn]
		if !ok {
			continue
		}
		req, err := q.CreateMaterialRequest(ctx, sqlcgen.CreateMaterialRequestParams{
			CompanyID:        p.CompanyID,
			MerchantID:       p.MerchantID,
			ProcedureTakenID: p.ID,
			AdmissionID:      p.AdmissionID,
			OriginLocationID: origins[fn],
			TargetLocationID: p.LocationID,
			RequestedBy:      actor,
		})
		if err != nil {
			return nil, false, fmt.Errorf("create material request (%s): %w", fn, err)
		}
		for _, kl := range lines {
			if _, err := q.CreateMaterialRequestLine(ctx, sqlcgen.CreateMaterialRequestLineParams{
				CompanyID:         p.CompanyID,
				MerchantID:        p.MerchantID,
				MaterialRequestID: req.ID,
				ItemID:            kl.ItemID,
				Quantity:          kl.Quantity,
				UnitID:            kl.UnitID,
				KitLineID:         kl.KitLineID,
			}); err != nil {
				return nil, false, fmt.Errorf("create material request line: %w", err)
			}
		}
		if err := notifyMaterialRequest(ctx, q, p.MerchantID, p.CompanyID, req.ID, actor, p.ProcedureName, targetName); err != nil {
			return nil, false, err
		}
		ids = append(ids, req.ID)
	}
	return ids, skipped, nil
}

// notifyMaterialRequest writes the gudang notification of one material
// request (spec §4.3: channel per merchant, message without clinical data —
// procedure name + target location only; payload carries the IDs).
func notifyMaterialRequest(ctx context.Context, q *sqlcgen.Queries, merchantID, companyID, reqID, actor pgtype.UUID, prosedurName, targetLocName string) error {
	req, err := q.GetMaterialRequest(ctx, reqID)
	if err != nil {
		return fmt.Errorf("load material request for notification: %w", err)
	}
	payload, err := json.Marshal(map[string]string{
		"material_request_id": reqID.String(),
		"procedure_taken_id":  req.ProcedureTakenID.String(),
		"admission_id":        req.AdmissionID.String(),
	})
	if err != nil {
		return fmt.Errorf("marshal notification payload: %w", err)
	}
	if _, err := q.CreateNotification(ctx, sqlcgen.CreateNotificationParams{
		CompanyID:      companyID,
		MerchantID:     merchantID,
		Channel:        "gudang",
		ReferenceTable: pgText("inventory.material_request"),
		ReferenceID:    reqID,
		Message:        fmt.Sprintf("Request bahan tindakan baru — %s · %s", prosedurName, targetLocName),
		Payload:        payload,
		CreatedBy:      actor,
	}); err != nil {
		return fmt.Errorf("create gudang notification: %w", err)
	}
	return nil
}

// readNotificationsByReference marks the notifications pointing at one
// business reference as read and returns how many rows changed.
func readNotificationsByReference(ctx context.Context, q *sqlcgen.Queries, refTable string, refID pgtype.UUID) (int64, error) {
	return q.MarkNotificationReadByReference(ctx, sqlcgen.MarkNotificationReadByReferenceParams{
		ReferenceTable: pgText(refTable),
		ReferenceID:    refID,
	})
}

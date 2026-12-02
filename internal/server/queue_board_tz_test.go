//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// TestQueueBoard_DateFilterUsesMerchantTimezone — ?date= selects tickets
// created on that merchant-local day, not the DB session's date.
func TestQueueBoard_DateFilterUsesMerchantTimezone(t *testing.T) {
	env := dnNewEnv(t, "board", dnTimezone)
	deptID := env.seedDepartment(t, "DNB")
	personID := env.seedPerson(t, "Board Person")
	midnight := dnLocalMidnight(t, dnTimezone)
	for _, tk := range []struct {
		number string
		at     time.Time
	}{
		{"DNB-BEFORE", midnight.Add(-time.Minute)},
		{"DNB-AFTER", midnight.Add(time.Minute)},
	} {
		if _, err := env.pool.Exec(context.Background(),
			"INSERT INTO operations.queue (company_id, merchant_id, queue_type, department_id, person_id, queue_number, status, created_at) VALUES ($1, $2, 'dokter', $3, $4, $5, 'waiting', $6)",
			env.companyID, env.merchantID, deptID, personID, tk.number, tk.at); err != nil {
			t.Fatalf("seed ticket %s: %v", tk.number, err)
		}
	}

	code, resp := qeRequest(t, env, http.MethodGet, "/api/v1/queue/board?queue_type=dokter&date="+midnight.Format("2006-01-02"), nil)
	if code != http.StatusOK {
		t.Fatalf("queue board expected 200, got %d: %v", code, resp)
	}
	rows, ok := resp["data"].([]any)
	if !ok {
		t.Fatalf("queue board data is not a list: %v", resp)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.(map[string]any)["QueueNumber"].(string))
	}
	if len(got) != 1 || got[0] != "DNB-AFTER" {
		t.Fatalf("queue board for local today = %v, want [DNB-AFTER]", got)
	}
}

// TestQueueBoard_DateRangeAndTotal — date_from/date_to filter inclusively and
// meta.total reports the filtered row count (server-side pagination meta).
func TestQueueBoard_DateRangeAndTotal(t *testing.T) {
	env := dnNewEnv(t, "boardrange", dnTimezone)
	deptID := env.seedDepartment(t, "DNR")
	personID := env.seedPerson(t, "Range Person")
	midnight := dnLocalMidnight(t, dnTimezone)
	h1 := midnight.Add(-24 * time.Hour) // yesterday
	h2 := midnight                      // today
	tickets := []struct {
		number string
		at     time.Time
	}{
		{"DNR-H1", h1.Add(time.Minute)},
		{"DNR-H2", h2.Add(time.Minute)},
		{"DNR-OLD", h1.Add(-48 * time.Hour)}, // outside range
	}
	for _, tk := range tickets {
		if _, err := env.pool.Exec(context.Background(),
			"INSERT INTO operations.queue (company_id, merchant_id, queue_type, department_id, person_id, queue_number, status, created_at) VALUES ($1, $2, 'dokter', $3, $4, $5, 'waiting', $6)",
			env.companyID, env.merchantID, deptID, personID, tk.number, tk.at); err != nil {
			t.Fatalf("seed ticket %s: %v", tk.number, err)
		}
	}

	// Rentang inklusif [h1, h2] → dua tiket, meta.total = 2.
	code, resp := qeRequest(t, env, http.MethodGet,
		"/api/v1/queue/board?queue_type=dokter&date_from="+h1.Format("2006-01-02")+"&date_to="+h2.Format("2006-01-02"), nil)
	if code != http.StatusOK {
		t.Fatalf("queue board expected 200, got %d: %v", code, resp)
	}
	rows, ok := resp["data"].([]any)
	if !ok {
		t.Fatalf("queue board data is not a list: %v", resp)
	}
	if len(rows) != 2 {
		t.Fatalf("queue board range rows = %d, want 2: %v", len(rows), resp)
	}
	meta, ok := resp["meta"].(map[string]any)
	if !ok {
		t.Fatalf("queue board meta missing: %v", resp)
	}
	if got := meta["total"].(float64); got != 2 {
		t.Fatalf("meta.total = %v, want 2", got)
	}

	// Tanpa rentang → seluruh tiket merchant+queue_type (3), total = 3.
	code, resp = qeRequest(t, env, http.MethodGet, "/api/v1/queue/board?queue_type=dokter", nil)
	if code != http.StatusOK {
		t.Fatalf("queue board expected 200, got %d: %v", code, resp)
	}
	rows, _ = resp["data"].([]any)
	if len(rows) != 3 {
		t.Fatalf("queue board all rows = %d, want 3", len(rows))
	}
	meta, _ = resp["meta"].(map[string]any)
	if got := meta["total"].(float64); got != 3 {
		t.Fatalf("meta.total = %v, want 3", got)
	}
}

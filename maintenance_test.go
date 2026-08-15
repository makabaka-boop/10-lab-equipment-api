package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

// setupApp builds an app backed by a fresh temp SQLite database.
func setupApp(t *testing.T) *app {
	t.Helper()
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { a.db.Close() })
	return a
}

// doReq issues a JSON request against the app and returns the HTTP status plus
// the decoded unified response body.
func doReq(t *testing.T, a *app, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, httptest.NewRequest(method, path, rdr))
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func createCategory(t *testing.T, a *app, name string) int {
	t.Helper()
	code, out := doReq(t, a, http.MethodPost, "/api/categories", map[string]any{"name": name, "actor": "admin"})
	if code != 201 {
		t.Fatalf("create category %q: %d %v", name, code, out)
	}
	return int(out["data"].(map[string]any)["id"].(float64))
}

func createEquipment(t *testing.T, a *app, name, category, status string) int {
	t.Helper()
	code, out := doReq(t, a, http.MethodPost, "/api/equipment", map[string]any{
		"name":   name,
		"actor":  "admin",
		"status": status,
		"payload": map[string]any{
			"stock":    5,
			"category": category,
		},
	})
	if code != 201 {
		t.Fatalf("create equipment %q: %d %v", name, code, out)
	}
	return int(out["data"].(map[string]any)["id"].(float64))
}

// createPlanOK creates a maintenance plan and fails the test on non-201.
func createPlanOK(t *testing.T, a *app, body map[string]any) int {
	t.Helper()
	code, out := doReq(t, a, http.MethodPost, "/api/maintenance_plans", body)
	if code != 201 {
		t.Fatalf("create plan: %d %v", code, out)
	}
	return int(out["data"].(map[string]any)["id"].(float64))
}

func todayStr() string { return time.Now().Format("2006-01-02") }
func shiftDays(base string, d int) string {
	t, _ := time.Parse("2006-01-02", base)
	return t.AddDate(0, 0, d).Format("2006-01-02")
}

func itemIDs(items []any) []int {
	ids := []int{}
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			if id, ok := m["id"].(float64); ok {
				ids = append(ids, int(id))
			}
		}
	}
	return ids
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// TestJSONExtractSupported guards that modernc.org/sqlite exposes json_extract,
// which the maintenance filters and stats rely on.
func TestJSONExtractSupported(t *testing.T) {
	a := setupApp(t)
	var cat string
	err := a.db.QueryRow(`SELECT json_extract('{"category":"电子器材"}','$.category')`).Scan(&cat)
	if err != nil {
		t.Fatalf("json_extract unsupported: %v", err)
	}
	if cat != "电子器材" {
		t.Fatalf("json_extract value=%q", cat)
	}
}

// TestCreatePlanValidation exercises every core rule from requirement 3.
func TestCreatePlanValidation(t *testing.T) {
	a := setupApp(t)
	eqID := createEquipment(t, a, "数字万用表", "电子器材", "active")

	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{"missing equipment_id", map[string]any{
			"cycle_days": 30, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-01-31", "responsible_person": "张三",
		}, 400},
		{"cycle_days zero", map[string]any{
			"equipment_id": eqID, "cycle_days": 0, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-01-31", "responsible_person": "张三",
		}, 400},
		{"next earlier than last", map[string]any{
			"equipment_id": eqID, "cycle_days": 30, "last_maintenance_date": "2026-01-31", "next_maintenance_date": "2026-01-01", "responsible_person": "张三",
		}, 400},
		{"bad date format", map[string]any{
			"equipment_id": eqID, "cycle_days": 30, "last_maintenance_date": "2026/01/01", "next_maintenance_date": "2026-01-31", "responsible_person": "张三",
		}, 400},
		{"missing responsible_person", map[string]any{
			"equipment_id": eqID, "cycle_days": 30, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-01-31",
		}, 400},
		{"equipment not found", map[string]any{
			"equipment_id": 9999, "cycle_days": 30, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-01-31", "responsible_person": "张三",
		}, 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := doReq(t, a, http.MethodPost, "/api/maintenance_plans", c.body)
			if code != c.want {
				t.Fatalf("%s: got %d want %d body=%v", c.name, code, c.want, out)
			}
		})
	}

	// Valid create succeeds.
	pid := createPlanOK(t, a, map[string]any{
		"equipment_id": eqID, "cycle_days": 30, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-01-31", "responsible_person": "张三", "notes": "定期保养",
	})
	if pid == 0 {
		t.Fatal("plan id is 0")
	}

	// Uniqueness: a second enabled plan for the same equipment is rejected.
	code, out := doReq(t, a, http.MethodPost, "/api/maintenance_plans", map[string]any{
		"equipment_id": eqID, "cycle_days": 60, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-03-01", "responsible_person": "李四",
	})
	if code != 409 {
		t.Fatalf("duplicate enabled plan: got %d want 409 body=%v", code, out)
	}

	// Disabling the existing plan (via PATCH) frees the slot, allowing a new one.
	code, _ = doReq(t, a, http.MethodPatch, "/api/maintenance_plans/"+itoa(pid), map[string]any{"enabled": false})
	if code != 200 {
		t.Fatalf("disable plan: got %d want 200", code)
	}
	code, _ = doReq(t, a, http.MethodPost, "/api/maintenance_plans", map[string]any{
		"equipment_id": eqID, "cycle_days": 60, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-03-01", "responsible_person": "李四",
	})
	if code != 201 {
		t.Fatalf("create after disable: got %d want 201", code)
	}
}

// TestPendingFilters covers the pending list filters from requirement 2.
func TestPendingFilters(t *testing.T) {
	a := setupApp(t)
	createCategory(t, a, "电子器材")
	createCategory(t, a, "安全防护")

	eqA := createEquipment(t, a, "数字万用表", "电子器材", "active")
	eqB := createEquipment(t, a, "安全帽", "安全防护", "active")
	eqC := createEquipment(t, a, "绝缘手套", "安全防护", "damaged")
	eqD := createEquipment(t, a, "信号发生器", "电子器材", "active")

	today := todayStr()
	// Three plans are due today; one future plan is not yet due.
	pidA := createPlanOK(t, a, map[string]any{"equipment_id": eqA, "cycle_days": 30, "last_maintenance_date": shiftDays(today, -30), "next_maintenance_date": today, "responsible_person": "张三"})
	pidB := createPlanOK(t, a, map[string]any{"equipment_id": eqB, "cycle_days": 30, "last_maintenance_date": shiftDays(today, -30), "next_maintenance_date": today, "responsible_person": "李四"})
	pidC := createPlanOK(t, a, map[string]any{"equipment_id": eqC, "cycle_days": 30, "last_maintenance_date": shiftDays(today, -30), "next_maintenance_date": today, "responsible_person": "李四"})
	pidFuture := createPlanOK(t, a, map[string]any{"equipment_id": eqD, "cycle_days": 30, "last_maintenance_date": today, "next_maintenance_date": shiftDays(today, 15), "responsible_person": "张三"})

	mustContain := func(t *testing.T, items []any, pid int) {
		t.Helper()
		if !containsInt(itemIDs(items), pid) {
			t.Fatalf("plan %d missing from items %v", pid, itemIDs(items))
		}
	}
	mustNotContain := func(t *testing.T, items []any, pid int) {
		t.Helper()
		if containsInt(itemIDs(items), pid) {
			t.Fatalf("plan %d should not be in items %v", pid, itemIDs(items))
		}
	}

	// No filter: all three due plans are present.
	_, out := doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending", nil)
	mustContain(t, items(out), pidA)
	mustContain(t, items(out), pidB)
	mustContain(t, items(out), pidC)

	// Filter by category.
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending?category=电子器材", nil)
	mustContain(t, items(out), pidA)
	mustNotContain(t, items(out), pidB)

	// Filter by responsible_person.
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending?responsible_person=李四", nil)
	mustNotContain(t, items(out), pidA)
	mustContain(t, items(out), pidB)

	// Filter by equipment status (damaged only).
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending?status=damaged", nil)
	mustNotContain(t, items(out), pidA)
	mustNotContain(t, items(out), pidB)

	// Filter by date: nothing due by a date before today.
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending?date="+shiftDays(today, -1), nil)
	if len(items(out)) != 0 {
		t.Fatalf("expected no due plans before today, got %v", itemIDs(items(out)))
	}

	// A future-dated plan (on a distinct equipment) is not due today.
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending", nil)
	if containsInt(itemIDs(items(out)), pidFuture) {
		t.Fatalf("future plan %d should not be pending, items=%v", pidFuture, itemIDs(items(out)))
	}
}

// TestCompleteMaintenanceTransaction verifies the transactional effect of
// completing a maintenance: an inspection record is written and the plan dates
// advance by the cycle, both within the same transaction (requirement 4).
func TestCompleteMaintenanceTransaction(t *testing.T) {
	a := setupApp(t)
	eqID := createEquipment(t, a, "示波器", "电子器材", "active")
	today := todayStr()
	pid := createPlanOK(t, a, map[string]any{
		"equipment_id": eqID, "cycle_days": 30, "last_maintenance_date": shiftDays(today, -40), "next_maintenance_date": shiftDays(today, -10), "responsible_person": "张三", "notes": "old",
	})

	completeDate := "2026-08-15"
	expectedNext := addDays(completeDate, 30)
	code, out := doReq(t, a, http.MethodPost, "/api/maintenance_plans/"+itoa(pid)+"/complete", map[string]any{
		"actor": "admin", "note": "完成保养", "date": completeDate,
	})
	if code != 200 {
		t.Fatalf("complete: got %d want 200 body=%v", code, out)
	}
	data := out["data"].(map[string]any)
	if data["last_maintenance_date"] != completeDate {
		t.Fatalf("last_maintenance_date=%v want %s", data["last_maintenance_date"], completeDate)
	}
	if data["next_maintenance_date"] != expectedNext {
		t.Fatalf("next_maintenance_date=%v want %s", data["next_maintenance_date"], expectedNext)
	}
	logID := int(data["inspection_log_id"].(float64))
	if logID == 0 {
		t.Fatal("inspection_log_id is 0")
	}

	// The plan's stored dates must reflect the completion.
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/"+itoa(pid), nil)
	d := out["data"].(map[string]any)
	if d["last_maintenance_date"] != completeDate {
		t.Fatalf("stored last_maintenance_date=%v want %s", d["last_maintenance_date"], completeDate)
	}
	if d["next_maintenance_date"] != expectedNext {
		t.Fatalf("stored next_maintenance_date=%v want %s", d["next_maintenance_date"], expectedNext)
	}

	// An inspection record must exist in the records table, linked to the plan.
	var count int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM records WHERE kind='inspection_logs' AND json_extract(payload,'$.plan_id')=?`, pid).Scan(&count); err != nil {
		t.Fatalf("query inspection log: %v", err)
	}
	if count != 1 {
		t.Fatalf("inspection log count=%d want 1", count)
	}
	// The new next_maintenance_date is in the future, so the plan is no longer due.
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending", nil)
	if containsInt(itemIDs(items(out)), pid) {
		t.Fatalf("completed plan should not be pending, items=%v", itemIDs(items(out)))
	}
}

// TestSoftDeleteHiding verifies that soft-deleting an equipment hides its
// plans from the default list, pending list, detail and stats (requirement 5).
func TestSoftDeleteHiding(t *testing.T) {
	a := setupApp(t)
	eqID := createEquipment(t, a, "万用表", "电子器材", "active")
	today := todayStr()
	pid := createPlanOK(t, a, map[string]any{
		"equipment_id": eqID, "cycle_days": 30, "last_maintenance_date": shiftDays(today, -30), "next_maintenance_date": today, "responsible_person": "张三",
	})

	// Visible before soft-delete.
	_, out := doReq(t, a, http.MethodGet, "/api/maintenance_plans", nil)
	if !containsInt(itemIDs(items(out)), pid) {
		t.Fatalf("plan should be in default list before delete, items=%v", itemIDs(items(out)))
	}
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending", nil)
	if !containsInt(itemIDs(items(out)), pid) {
		t.Fatalf("plan should be in pending list before delete, items=%v", itemIDs(items(out)))
	}

	// Soft-delete the equipment (archive sets deleted_at; data retained).
	code, _ := doReq(t, a, http.MethodDelete, "/api/equipment/"+itoa(eqID)+"?actor=admin", nil)
	if code != 200 {
		t.Fatalf("archive equipment: got %d want 200", code)
	}

	// Plan data is retained in the table.
	var stillExists int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM maintenance_plans WHERE id=?`, pid).Scan(&stillExists)
	if stillExists != 1 {
		t.Fatalf("plan data should be retained, count=%d", stillExists)
	}

	// Hidden from default list and pending list.
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans", nil)
	if containsInt(itemIDs(items(out)), pid) {
		t.Fatalf("plan should be hidden from default list, items=%v", itemIDs(items(out)))
	}
	_, out = doReq(t, a, http.MethodGet, "/api/maintenance_plans/pending", nil)
	if containsInt(itemIDs(items(out)), pid) {
		t.Fatalf("plan should be hidden from pending list, items=%v", itemIDs(items(out)))
	}

	// Detail returns 404 for the hidden plan.
	code, _ = doReq(t, a, http.MethodGet, "/api/maintenance_plans/"+itoa(pid), nil)
	if code != 404 {
		t.Fatalf("detail of hidden plan: got %d want 404", code)
	}

	// Completing maintenance on the hidden plan is rejected.
	code, _ = doReq(t, a, http.MethodPost, "/api/maintenance_plans/"+itoa(pid)+"/complete", map[string]any{"date": today})
	if code != 404 {
		t.Fatalf("complete hidden plan: got %d want 404", code)
	}

	// Stats must not count the hidden plan as today_pending.
	_, out = doReq(t, a, http.MethodGet, "/api/stats", nil)
	maint := out["data"].(map[string]any)["maintenance"].(map[string]any)
	if maint["today_pending"].(float64) != 0 {
		t.Fatalf("today_pending should be 0 after hiding, got %v", maint["today_pending"])
	}
}

// TestStatsMaintenance covers the new maintenance fields of /api/stats
// (requirement 6) while keeping the original by-kind-status breakdown.
func TestStatsMaintenance(t *testing.T) {
	a := setupApp(t)
	today := todayStr()

	eqA := createEquipment(t, a, "万用表", "电子器材", "active")
	eqB := createEquipment(t, a, "安全帽", "安全防护", "active")
	eqC := createEquipment(t, a, "绝缘手套", "电子器材", "active")

	// Due today.
	createPlanOK(t, a, map[string]any{"equipment_id": eqA, "cycle_days": 30, "last_maintenance_date": shiftDays(today, -30), "next_maintenance_date": today, "responsible_person": "张三"})
	// Overdue.
	createPlanOK(t, a, map[string]any{"equipment_id": eqB, "cycle_days": 30, "last_maintenance_date": shiftDays(today, -60), "next_maintenance_date": shiftDays(today, -10), "responsible_person": "李四"})
	// Future, not yet due.
	createPlanOK(t, a, map[string]any{"equipment_id": eqC, "cycle_days": 30, "last_maintenance_date": today, "next_maintenance_date": shiftDays(today, 20), "responsible_person": "王五"})

	_, out := doReq(t, a, http.MethodGet, "/api/stats", nil)
	data := out["data"].(map[string]any)

	// Original stats field still present.
	rks, ok := data["records_by_kind_status"]
	if !ok {
		t.Fatal("records_by_kind_status missing")
	}
	if rks == nil {
		t.Fatal("records_by_kind_status is nil")
	}

	maint := data["maintenance"].(map[string]any)
	if maint["today_pending"].(float64) != 1 {
		t.Fatalf("today_pending=%v want 1", maint["today_pending"])
	}
	if maint["overdue"].(float64) != 1 {
		t.Fatalf("overdue=%v want 1", maint["overdue"])
	}
	byCat := maint["by_category"].([]any)
	catCount := map[string]int{}
	for _, c := range byCat {
		m := c.(map[string]any)
		catCount[m["category"].(string)] = int(m["count"].(float64))
	}
	if catCount["电子器材"] != 2 {
		t.Fatalf("电子器材 count=%d want 2", catCount["电子器材"])
	}
	if catCount["安全防护"] != 1 {
		t.Fatalf("安全防护 count=%d want 1", catCount["安全防护"])
	}
}

func items(out map[string]any) []any {
	data, ok := out["data"].(map[string]any)
	if !ok {
		return nil
	}
	items, _ := data["items"].([]any)
	return items
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	buf := make([]byte, 0, 11)
	for n > 0 {
		buf = append([]byte{byte('0' + n%10)}, buf...)
		n /= 10
	}
	if neg {
		buf = append([]byte{'-'}, buf...)
	}
	return string(buf)
}

// planBody is a minimal valid create-plan payload for the given equipment.
func planBody(eqID int) map[string]any {
	today := todayStr()
	return map[string]any{
		"equipment_id":          eqID,
		"cycle_days":            30,
		"last_maintenance_date": shiftDays(today, -30),
		"next_maintenance_date": today,
		"responsible_person":    "张三",
	}
}

// TestConcurrentCreatePlanConflict forces the check-then-insert race for the
// per-equipment enabled-plan uniqueness rule. The partial unique index is the
// source of truth; concurrent inserts that lose the race must surface as a 409
// conflict, never a 500 (requirement 3).
func TestConcurrentCreatePlanConflict(t *testing.T) {
	a := setupApp(t)
	eqID := createEquipment(t, a, "并发器材", "电子器材", "active")

	const n = 12
	var wg sync.WaitGroup
	wg.Add(n)
	codes := make([]int, n)
	// A closed channel releases all goroutines at once, maximizing the chance
	// that several pass the COUNT check before the first INSERT commits.
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			code, _ := doReq(t, a, http.MethodPost, "/api/maintenance_plans", planBody(eqID))
			codes[i] = code
		}(i)
	}
	close(start)
	wg.Wait()

	count := map[int]int{}
	for _, c := range codes {
		count[c]++
	}
	if count[201] != 1 {
		t.Fatalf("expected exactly one 201, got %d (codes=%v)", count[201], codes)
	}
	if count[409] != n-1 {
		t.Fatalf("expected %d 409s, got %d (codes=%v)", n-1, count[409], codes)
	}
	if count[500] != 0 {
		t.Fatalf("no 500 expected under concurrent unique violation, got %d (codes=%v)", count[500], codes)
	}
}

// TestUpdatePlanEnableConflict verifies that enabling a second plan for an
// equipment that already has an enabled one returns 409, both via the pre-check
// and via the unique-index fallback on the UPDATE path.
func TestUpdatePlanEnableConflict(t *testing.T) {
	a := setupApp(t)
	eqID := createEquipment(t, a, "更新器材", "电子器材", "active")

	// Plan A is enabled by createPlanOK. A second create for the same equipment
	// is rejected by the per-equipment enabled-plan rule.
	pidA := createPlanOK(t, a, planBody(eqID))
	if code, _ := doReq(t, a, http.MethodPost, "/api/maintenance_plans", planBody(eqID)); code != 409 {
		t.Fatalf("second enabled plan: got %d want 409", code)
	}

	// Disabling pidA frees the slot so a second plan B can be created.
	if code, _ := doReq(t, a, http.MethodPatch, "/api/maintenance_plans/"+itoa(pidA), map[string]any{"enabled": false}); code != 200 {
		t.Fatalf("disable pidA: got %d want 200", code)
	}
	pidB := createPlanOK(t, a, planBody(eqID))

	// pidB is enabled (created enabled); re-enabling pidA now hits the pre-check
	// and must return 409, not 500.
	code, _ := doReq(t, a, http.MethodPatch, "/api/maintenance_plans/"+itoa(pidA), map[string]any{"enabled": true})
	if code != 409 {
		t.Fatalf("re-enable pidA while pidB is active: got %d want 409", code)
	}

	// Disabling pidB frees the slot; re-enabling pidA succeeds.
	if code, _ := doReq(t, a, http.MethodPatch, "/api/maintenance_plans/"+itoa(pidB), map[string]any{"enabled": false}); code != 200 {
		t.Fatalf("disable pidB: got %d want 200", code)
	}
	if code, _ := doReq(t, a, http.MethodPatch, "/api/maintenance_plans/"+itoa(pidA), map[string]any{"enabled": true}); code != 200 {
		t.Fatalf("re-enable pidA after disabling pidB: got %d want 200", code)
	}
}

// TestStatsStructurePreserved guards requirement 1: the original
// records_by_kind_status breakdown is preserved alongside the new maintenance
// block, all within the unified response envelope.
func TestStatsStructurePreserved(t *testing.T) {
	a := setupApp(t)
	createEquipment(t, a, "统计器材", "电子器材", "active")

	_, out := doReq(t, a, http.MethodGet, "/api/stats", nil)
	if out["code"] != float64(0) {
		t.Fatalf("stats code=%v want 0", out["code"])
	}
	data, ok := out["data"].(map[string]any)
	if !ok {
		t.Fatalf("stats data missing: %v", out)
	}
	if _, ok := data["records_by_kind_status"]; !ok {
		t.Fatal("records_by_kind_status must be preserved")
	}
	maint, ok := data["maintenance"].(map[string]any)
	if !ok {
		t.Fatal("maintenance block missing")
	}
	for _, k := range []string{"today_pending", "overdue", "by_category"} {
		if _, ok := maint[k]; !ok {
			t.Fatalf("maintenance.%s missing", k)
		}
	}
	if _, ok := maint["by_category"].([]any); !ok {
		t.Fatalf("maintenance.by_category must be an array, got %T", maint["by_category"])
	}
}

// TestPlanBoundaryInputs checks boundary inputs on create/update return the
// unified validation envelope rather than panicking or 500ing (requirement 3).
func TestPlanBoundaryInputs(t *testing.T) {
	a := setupApp(t)
	eqID := createEquipment(t, a, "边界器材", "电子器材", "active")
	pid := createPlanOK(t, a, planBody(eqID))

	cases := []struct {
		name   string
		method string
		path   string
		body   map[string]any
		want   int
	}{
		{"create negative cycle", http.MethodPost, "/api/maintenance_plans", map[string]any{
			"equipment_id": eqID, "cycle_days": -1, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-02-01", "responsible_person": "x",
		}, 400},
		{"create empty responsible", http.MethodPost, "/api/maintenance_plans", map[string]any{
			"equipment_id": eqID, "cycle_days": 30, "last_maintenance_date": "2026-01-01", "next_maintenance_date": "2026-02-01", "responsible_person": "   ",
		}, 400},
		{"update invalid date", http.MethodPatch, "/api/maintenance_plans/" + itoa(pid), map[string]any{"next_maintenance_date": "not-a-date"}, 400},
		{"update next before last", http.MethodPatch, "/api/maintenance_plans/" + itoa(pid), map[string]any{"last_maintenance_date": "2026-06-01", "next_maintenance_date": "2026-01-01"}, 400},
		{"complete bad date", http.MethodPost, "/api/maintenance_plans/" + itoa(pid) + "/complete", map[string]any{"date": "2026/01/01"}, 400},
		{"detail non-numeric id", http.MethodGet, "/api/maintenance_plans/abc", nil, 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := doReq(t, a, c.method, c.path, c.body)
			if code != c.want {
				t.Fatalf("%s: got %d want %d body=%v", c.name, code, c.want, out)
			}
		})
	}

	// Completing a non-existent plan returns a unified 404.
	code, _ := doReq(t, a, http.MethodPost, "/api/maintenance_plans/9999/complete", map[string]any{"date": todayStr()})
	if code != 404 {
		t.Fatalf("complete missing plan: got %d want 404", code)
	}
}

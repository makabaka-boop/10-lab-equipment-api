package main

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
)

// makeComp creates a compensation via a damaged return and returns its id.
func makeComp(t *testing.T, a *app, amount float64) int64 {
	t.Helper()
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	rr := returnEquip(a, "admin", bid, map[string]any{
		"condition": "damaged", "actual_return_date": "2026-08-20",
		"compensation": map[string]any{"amount": amount, "status": "pending"},
	})
	assertDone(t, rr)
	return latestCompID(t, a)
}

// req 5: audit covers create, confirmed/waived/completed, soft-delete; note parseable
// with from_status/to_status. completed 记录不可软删除，故软删除审计在非 completed 记录上验证。
func TestAuditCoverage(t *testing.T) {
	a := newTestApp(t)
	cid := makeComp(t, a, 100)

	// create audit: from_status="" to_status=pending
	notes := auditNotes(t, a, cid)
	if len(notes) == 0 || !parseAuditHas(t, notes[0], "", "pending") {
		t.Fatalf("create audit note missing/invalid: %v", notes)
	}

	// confirmed
	expectCode(t, patchComp(a, cid, map[string]any{"status": "confirmed"}), 200, 0)
	// waived
	expectCode(t, patchComp(a, cid, map[string]any{"status": "waived"}), 200, 0)
	// completed
	expectCode(t, patchComp(a, cid, map[string]any{"status": "completed"}), 200, 0)
	// completed 记录不可软删除（不可变性约束同样限制 DELETE）——必须 409，且不写审计
	expectCode(t, deleteComp(a, cid, "admin"), 409, 409)

	notes = auditNotes(t, a, cid)
	// expect: create(pending), status(pending->confirmed), status(confirmed->waived),
	// status(waived->completed) — 被拒的 DELETE 不产生审计
	if len(notes) != 4 {
		t.Fatalf("expected 4 audit notes, got %d: %v", len(notes), notes)
	}
	if !parseAuditHas(t, notes[1], "pending", "confirmed") {
		t.Fatalf("note[1] invalid: %s", notes[1])
	}
	if !parseAuditHas(t, notes[2], "confirmed", "waived") {
		t.Fatalf("note[2] invalid: %s", notes[2])
	}
	if !parseAuditHas(t, notes[3], "waived", "completed") {
		t.Fatalf("note[3] invalid: %s", notes[3])
	}

	// 软删除审计格式在非 completed 记录上验证：from_status -> "deleted"
	cid2 := makeComp(t, a, 50)
	expectCode(t, deleteComp(a, cid2, "admin"), 200, 0)
	notes2 := auditNotes(t, a, cid2)
	if len(notes2) != 2 || !parseAuditHas(t, notes2[0], "", "pending") || !parseAuditHas(t, notes2[1], "pending", "deleted") {
		t.Fatalf("cid2 audit notes invalid: %v", notes2)
	}
}

// parseAuditHas parses an audit note JSON and checks from_status/to_status.
func parseAuditHas(t *testing.T, note, from, to string) bool {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal([]byte(note), &m); err != nil {
		t.Fatalf("audit note not parseable: %q (%v)", note, err)
	}
	return m["from_status"] == from && m["to_status"] == to
}

// req 5: concurrent status update cannot let completed be overwritten.
// Deterministic: set completed, then concurrent PATCHes all fail and status stays completed.
func TestConcurrentCompletedNotOverwritten(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		a := newTestApp(t)
		cid := makeComp(t, a, 50)
		// bring to completed
		expectCode(t, patchComp(a, cid, map[string]any{"status": "completed"}), 200, 0)

		const n = 15
		var wg sync.WaitGroup
		results := make([]int, n)
		var mu sync.Mutex
		idx := 0
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// try to modify a completed record in various ways
				rr := patchComp(a, cid, map[string]any{"status": "pending", "amount": 999, "processing_note": "x"})
				mu.Lock()
				results[idx] = rr.Code
				idx++
				mu.Unlock()
			}()
		}
		wg.Wait()

		for _, c := range results {
			if c != 409 {
				t.Fatalf("iter %d: concurrent PATCH on completed got %d, want 409", iter, c)
			}
		}
		if s := compStatus(t, a, cid); s != "completed" {
			t.Fatalf("iter %d: status=%q want completed", iter, s)
		}
		if amt := compAmount(t, a, cid); amt != 50 {
			t.Fatalf("iter %d: amount=%v want 50", iter, amt)
		}
	}
}

// req 5: concurrent transition race — mixed completed/confirmed PATCHes. Final status is
// stable (never corrupted/panic), and completed (if reached) is never reverted.
func TestConcurrentStatusTransitionRace(t *testing.T) {
	for iter := 0; iter < 30; iter++ {
		a := newTestApp(t)
		cid := makeComp(t, a, 10)

		const n = 12
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				status := "confirmed"
				if i%2 == 0 {
					status = "completed"
				}
				patchComp(a, cid, map[string]any{"status": status})
			}(i)
		}
		wg.Wait()

		s := compStatus(t, a, cid)
		if s != "confirmed" && s != "completed" {
			t.Fatalf("iter %d: status=%q want confirmed or completed", iter, s)
		}
		// if completed, a subsequent confirmed PATCH must fail
		if s == "completed" {
			expectCode(t, patchComp(a, cid, map[string]any{"status": "confirmed"}), 409, 409)
		}
	}
}

// req 6: soft delete keeps the row in the table but hides it from list/detail/borrow-detail.
func TestSoftDeleteHidesButKeepsRow(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "actual_return_date": "2026-08-20", "compensation": map[string]any{"amount": 80}})
	cid := latestCompID(t, a)

	// detail visible before delete
	expectCode(t, getComp(a, cid), 200, 0)
	// borrow detail shows the compensation
	rr := do(a, http.MethodGet, "/api/borrows/"+itoa(bid), nil)
	comps := decode(t, rr)["data"].(map[string]any)["compensations"].([]any)
	if len(comps) != 1 {
		t.Fatalf("borrow detail comps=%d want 1", len(comps))
	}

	// soft delete
	expectCode(t, deleteComp(a, cid, "admin"), 200, 0)

	// row still exists in table (with deleted_at set)
	var deletedAt *string
	if err := a.db.QueryRow(`SELECT deleted_at FROM damage_compensations WHERE id=?`, cid).Scan(&deletedAt); err != nil {
		t.Fatalf("row should still exist: %v", err)
	}
	if deletedAt == nil {
		t.Fatalf("deleted_at should be set")
	}

	// detail hidden -> 404
	expectCode(t, getComp(a, cid), 404, 404)
	// list does not include it
	rr = do(a, http.MethodGet, "/api/compensations", nil)
	items := decode(t, rr)["data"].(map[string]any)["items"].([]any)
	for _, it := range items {
		if int64(it.(map[string]any)["id"].(float64)) == cid {
			t.Fatalf("soft-deleted comp appears in list")
		}
	}
	// borrow detail hides it
	rr = do(a, http.MethodGet, "/api/borrows/"+itoa(bid), nil)
	comps = decode(t, rr)["data"].(map[string]any)["compensations"].([]any)
	if len(comps) != 0 {
		t.Fatalf("borrow detail comps after delete=%d want 0", len(comps))
	}
}

// req 6: duplicate delete returns 404 (correct).
func TestDuplicateDelete(t *testing.T) {
	a := newTestApp(t)
	cid := makeComp(t, a, 30)

	expectCode(t, deleteComp(a, cid, "admin"), 200, 0)
	// second delete -> 404 (already soft-deleted)
	expectCode(t, deleteComp(a, cid, "admin"), 404, 404)
	// delete of non-existent id -> 404
	expectCode(t, deleteComp(a, 999999, "admin"), 404, 404)
}

// req 7: list filters by student_id/equipment_id/status/return_date; invalid filter -> 400.
func TestCompListFilters(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 10)

	// create two compensations: damaged (pending) and lost (confirmed)
	bid1 := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	returnEquip(a, "admin", bid1, map[string]any{"condition": "damaged", "actual_return_date": "2026-08-20", "compensation": map[string]any{"amount": 100, "status": "pending"}})
	cid1 := latestCompID(t, a)
	adjustStock(a, "admin", eid, 1) // restore stock for next borrow (lost won't restore, so add)
	bid2 := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	returnEquip(a, "admin", bid2, map[string]any{"condition": "lost", "actual_return_date": "2026-08-21", "compensation": map[string]any{"amount": 200, "status": "confirmed"}})
	cid2 := latestCompID(t, a)
	patchComp(a, cid2, map[string]any{"status": "confirmed"})

	// filter by student_id
	rr := do(a, http.MethodGet, "/api/compensations?student_id="+itoa(sid), nil)
	items := decode(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("student_id filter: %d items want 2", len(items))
	}

	// filter by equipment_id
	rr = do(a, http.MethodGet, "/api/compensations?equipment_id="+itoa(eid), nil)
	items = decode(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("equipment_id filter: %d items want 2", len(items))
	}

	// filter by status=pending -> only cid1
	rr = do(a, http.MethodGet, "/api/compensations?status=pending", nil)
	items = decode(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 || int64(items[0].(map[string]any)["id"].(float64)) != cid1 {
		t.Fatalf("status=pending filter: %v", items)
	}

	// filter by return_date=2026-08-20 -> only cid1
	rr = do(a, http.MethodGet, "/api/compensations?return_date=2026-08-20", nil)
	items = decode(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 || int64(items[0].(map[string]any)["id"].(float64)) != cid1 {
		t.Fatalf("return_date filter: %v", items)
	}

	// invalid filters -> 400 (not ignored)
	rr = do(a, http.MethodGet, "/api/compensations?student_id=abc", nil)
	expectCode(t, rr, 400, 400)
	rr = do(a, http.MethodGet, "/api/compensations?equipment_id=1.5", nil)
	expectCode(t, rr, 400, 400)
	rr = do(a, http.MethodGet, "/api/compensations?status=bogus", nil)
	expectCode(t, rr, 400, 400)
	rr = do(a, http.MethodGet, "/api/compensations?return_date=2026-8-20", nil)
	expectCode(t, rr, 400, 400)
	rr = do(a, http.MethodGet, "/api/compensations?return_date_from=notadate", nil)
	expectCode(t, rr, 400, 400)
}

// req 7: detail fields correct.
func TestCompDetailFields(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "李四")
	eid := seedEquipment(t, a, "示波器", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	returnEquip(a, "admin", bid, map[string]any{
		"condition": "damaged", "actual_return_date": "2026-08-22",
		"compensation": map[string]any{"amount": 150.5, "status": "pending", "processing_note": "屏幕裂", "responsible_confirmer": "t01"},
	})
	cid := latestCompID(t, a)

	rr := getComp(a, cid)
	expectCode(t, rr, 200, 0)
	data := decode(t, rr)["data"].(map[string]any)
	checks := map[string]any{
		"id":                    float64(cid),
		"borrow_id":             float64(bid),
		"student_id":            float64(sid),
		"equipment_id":          float64(eid),
		"amount":                150.5,
		"status":                "pending",
		"processing_note":       "屏幕裂",
		"responsible_confirmer": "t01",
		"return_condition":      "damaged",
		"return_date":           "2026-08-22",
	}
	for k, want := range checks {
		if data[k] != want {
			t.Fatalf("detail field %s=%v want %v", k, data[k], want)
		}
	}
	if data["created_at"] == nil || data["created_at"] == "" {
		t.Fatalf("created_at missing")
	}
}

// req 8: borrow detail links compensations; DB error in compensation read is propagated
// (not silently faked as an empty array). Adjusted function signature returns error -> 500.
func TestBorrowDetailDBErrorPropagated(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "actual_return_date": "2026-08-20", "compensation": map[string]any{"amount": 10}})

	// normal: borrow detail shows compensation
	rr := do(a, http.MethodGet, "/api/borrows/"+itoa(bid), nil)
	expectCode(t, rr, 200, 0)
	comps := decode(t, rr)["data"].(map[string]any)["compensations"].([]any)
	if len(comps) != 1 {
		t.Fatalf("comps=%d want 1", len(comps))
	}

	// simulate DB error: drop the table, then GET borrow detail must return 500, not 200
	if _, err := a.db.Exec(`DROP TABLE damage_compensations`); err != nil {
		t.Fatal(err)
	}
	rr = do(a, http.MethodGet, "/api/borrows/"+itoa(bid), nil)
	if rr.Code != 500 {
		t.Fatalf("expected 500 on DB error, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// req 8: non-borrow records must not include a compensations field.
func TestNonBorrowDetailNoCompensations(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	rr := do(a, http.MethodGet, "/api/students/"+itoa(sid), nil)
	expectCode(t, rr, 200, 0)
	data := decode(t, rr)["data"].(map[string]any)
	if _, ok := data["compensations"]; ok {
		t.Fatalf("non-borrow detail should not have compensations field")
	}
}

// req 9: stats pending count, amount total excludes waived/soft-deleted,
// damage_rate includes damaged+lost with 0 denom -> 0; original counts preserved.
func TestStats(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 20)

	// no returns yet: damage_rate 0 (denom 0), no compensations
	rr := do(a, http.MethodGet, "/api/stats", nil)
	data := decode(t, rr)["data"].(map[string]any)
	if data["pending_compensations"].(float64) != 0 {
		t.Fatalf("pending=%v want 0", data["pending_compensations"])
	}
	if data["compensation_amount_total"].(float64) != 0 {
		t.Fatalf("amount_total=%v want 0", data["compensation_amount_total"])
	}
	if data["damage_rate"].(float64) != 0 {
		t.Fatalf("damage_rate=%v want 0 (denom 0)", data["damage_rate"])
	}
	// original counts present
	counts := data["counts"].([]any)
	if len(counts) == 0 {
		t.Fatalf("counts empty")
	}

	// 3 borrows: good, damaged, lost
	bGood := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	returnEquip(a, "admin", bGood, map[string]any{"condition": "good", "actual_return_date": "2026-08-20"})

	bDmg := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	returnEquip(a, "admin", bDmg, map[string]any{"condition": "damaged", "actual_return_date": "2026-08-20", "compensation": map[string]any{"amount": 100, "status": "pending"}})
	cDmg := latestCompID(t, a)

	bLost := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})
	adjustStock(a, "admin", eid, 1) // lost won't restore; ensure stock for borrow
	returnEquip(a, "admin", bLost, map[string]any{"condition": "lost", "actual_return_date": "2026-08-21", "compensation": map[string]any{"amount": 200, "status": "confirmed"}})
	cLost := latestCompID(t, a)
	patchComp(a, cLost, map[string]any{"status": "confirmed"})

	rr = do(a, http.MethodGet, "/api/stats", nil)
	data = decode(t, rr)["data"].(map[string]any)
	// pending: only cDmg (cLost is confirmed)
	if data["pending_compensations"].(float64) != 1 {
		t.Fatalf("pending=%v want 1", data["pending_compensations"])
	}
	// amount total: 100 (pending) + 200 (confirmed) = 300 (excludes nothing here)
	if data["compensation_amount_total"].(float64) != 300 {
		t.Fatalf("amount_total=%v want 300", data["compensation_amount_total"])
	}
	// damage_rate: 2 damaged/lost out of 3 returns, rounded to 4 decimals (0.6667)
	if data["damage_rate"].(float64) != 0.6667 {
		t.Fatalf("damage_rate=%v want 0.6667", data["damage_rate"])
	}

	// waive cDmg -> pending drops to 0, amount total excludes waived -> 200
	expectCode(t, patchComp(a, cDmg, map[string]any{"status": "waived"}), 200, 0)
	rr = do(a, http.MethodGet, "/api/stats", nil)
	data = decode(t, rr)["data"].(map[string]any)
	if data["pending_compensations"].(float64) != 0 {
		t.Fatalf("after waive pending=%v want 0", data["pending_compensations"])
	}
	if data["compensation_amount_total"].(float64) != 200 {
		t.Fatalf("after waive amount_total=%v want 200", data["compensation_amount_total"])
	}

	// soft-delete cLost -> amount total excludes soft-deleted -> 0; damage_rate unchanged (borrows still returned)
	expectCode(t, deleteComp(a, cLost, "admin"), 200, 0)
	rr = do(a, http.MethodGet, "/api/stats", nil)
	data = decode(t, rr)["data"].(map[string]any)
	if data["compensation_amount_total"].(float64) != 0 {
		t.Fatalf("after delete amount_total=%v want 0", data["compensation_amount_total"])
	}
	if data["damage_rate"].(float64) != 0.6667 {
		t.Fatalf("after delete damage_rate=%v want 0.6667", data["damage_rate"])
	}
}

// req 10: SQLite table CHECK constraints + unique-not-deleted constraint;
// same borrow cannot generate duplicate non-deleted compensation.
func TestDBConstraints(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})

	// CHECK amount >= 0
	_, err := a.db.Exec(`INSERT INTO damage_compensations(borrow_id,student_id,equipment_id,amount,status,return_condition,return_date) VALUES(?,?,?, -1,'pending','damaged','2026-08-20')`, bid, sid, eid)
	if err == nil {
		t.Fatal("expected CHECK(amount>=0) violation")
	}
	// CHECK status enum
	_, err = a.db.Exec(`INSERT INTO damage_compensations(borrow_id,student_id,equipment_id,amount,status,return_condition,return_date) VALUES(?,?,?, 0,'bogus','damaged','2026-08-20')`, bid, sid, eid)
	if err == nil {
		t.Fatal("expected CHECK(status) violation")
	}
	// CHECK return_condition enum ('good' not allowed)
	_, err = a.db.Exec(`INSERT INTO damage_compensations(borrow_id,student_id,equipment_id,amount,status,return_condition,return_date) VALUES(?,?,?, 0,'pending','good','2026-08-20')`, bid, sid, eid)
	if err == nil {
		t.Fatal("expected CHECK(return_condition) violation")
	}

	// first non-deleted comp ok
	if _, err := a.db.Exec(`INSERT INTO damage_compensations(borrow_id,student_id,equipment_id,amount,status,return_condition,return_date) VALUES(?,?,?, 10,'pending','damaged','2026-08-20')`, bid, sid, eid); err != nil {
		t.Fatalf("first comp insert: %v", err)
	}
	// second non-deleted comp for same borrow -> unique violation
	_, err = a.db.Exec(`INSERT INTO damage_compensations(borrow_id,student_id,equipment_id,amount,status,return_condition,return_date) VALUES(?,?,?, 20,'pending','damaged','2026-08-20')`, bid, sid, eid)
	if err == nil {
		t.Fatal("expected unique violation for second non-deleted comp")
	}
	// soft-delete first, then insert again -> ok (partial unique index on non-deleted)
	if _, err := a.db.Exec(`UPDATE damage_compensations SET deleted_at='2026-08-20T00:00:00Z' WHERE borrow_id=?`, bid); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO damage_compensations(borrow_id,student_id,equipment_id,amount,status,return_condition,return_date) VALUES(?,?,?, 30,'pending','damaged','2026-08-20')`, bid, sid, eid); err != nil {
		t.Fatalf("insert after soft-delete: %v", err)
	}
}

// req 10: same borrow cannot generate duplicate compensation via API (return twice -> 409).
func TestNoDuplicateCompViaAPI(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})

	assertDone(t, returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "actual_return_date": "2026-08-20", "compensation": map[string]any{"amount": 10}}))
	// second return -> 409, no second compensation
	expectCode(t, returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "actual_return_date": "2026-08-20", "compensation": map[string]any{"amount": 20}}), 409, 409)
	if c := compCount(t, a, bid); c != 1 {
		t.Fatalf("comps=%d want 1", c)
	}
}

// req 12: completed compensation is immutable — both PATCH and DELETE (soft delete) are
// blocked. DELETE would make the record vanish from detail/list/stats, violating the
// 「已完成赔偿记录不可再次修改」 constraint; it must be rejected with the same 409 as PATCH.
func TestCompletedBlocksDelete(t *testing.T) {
	a := newTestApp(t)
	cid := makeComp(t, a, 40)
	expectCode(t, patchComp(a, cid, map[string]any{"status": "completed"}), 200, 0)
	// PATCH blocked
	expectCode(t, patchComp(a, cid, map[string]any{"amount": 1}), 409, 409)
	// DELETE blocked (not 200) — completed is immutable
	expectCode(t, deleteComp(a, cid, "admin"), 409, 409)
	if msg := messageOf(t, deleteComp(a, cid, "admin")); msg != "compensation_completed" {
		t.Fatalf("delete completed message=%q want compensation_completed", msg)
	}
	// still visible, not soft-deleted
	expectCode(t, getComp(a, cid), 200, 0)
	var deletedAt *string
	if err := a.db.QueryRow(`SELECT deleted_at FROM damage_compensations WHERE id=?`, cid).Scan(&deletedAt); err != nil {
		t.Fatalf("row missing: %v", err)
	}
	if deletedAt != nil {
		t.Fatalf("completed comp was soft-deleted")
	}
}

// req 11: compensations id must be a number; non-numeric id -> 400.
func TestCompNonNumericID(t *testing.T) {
	a := newTestApp(t)
	expectCode(t, do(a, http.MethodGet, "/api/compensations/abc", nil), 400, 400)
	expectCode(t, do(a, http.MethodPatch, "/api/compensations/abc", map[string]any{"status": "confirmed"}), 400, 400)
	expectCode(t, do(a, http.MethodDelete, "/api/compensations/abc?actor=admin", nil), 400, 400)
}

// req 11: compensations path with too many parts -> 404.
func TestCompPathTooLong(t *testing.T) {
	a := newTestApp(t)
	expectCode(t, do(a, http.MethodGet, "/api/compensations/1/extra", nil), 404, 404)
}

package main

import (
	"net/http"
	"sync"
	"testing"
)

// req 1: borrow/return/adjust success responses are exactly {"code":0,"message":"done"}.
func TestActionSuccessResponsesExact(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "数字万用表", 10)

	// borrow_equipment
	rr := do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"student_id": sid, "quantity": 2, "expected_return_date": "2026-09-01"},
	})
	assertDone(t, rr)

	bid := latestBorrowID(t, a)

	// adjust_stock
	rr = adjustStock(a, "admin", eid, 3)
	assertDone(t, rr)

	// return_equipment (good)
	rr = returnEquip(a, "admin", bid, map[string]any{"condition": "good", "actual_return_date": "2026-08-20"})
	assertDone(t, rr)
}

func latestBorrowID(t *testing.T, a *app) int64 {
	t.Helper()
	var id int64
	if err := a.db.QueryRow(`SELECT id FROM records WHERE kind='borrows' ORDER BY id DESC LIMIT 1`).Scan(&id); err != nil {
		t.Fatalf("latest borrow id: %v", err)
	}
	return id
}

// req 1: unknown action / wrong method / missing fields are not "done".
func TestActionFailures(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)

	// unknown action (mark_damaged is a real action and must succeed — use a truly
	// unknown name to exercise the unknown_action path).
	expectCode(t, do(a, http.MethodPost, "/api/actions/mark_damaged", map[string]any{"actor": "a", "target_id": eid}), 200, 0)
	expectCode(t, do(a, http.MethodPost, "/api/actions/no_such_action", map[string]any{"actor": "a", "target_id": eid}), 404, 404)

	// wrong method
	expectCode(t, do(a, http.MethodGet, "/api/actions/borrow_equipment", nil), 405, 405)

	// missing actor
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"target_id": eid, "payload": map[string]any{"student_id": sid},
	}), 400, 400)

	// missing target_id
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "payload": map[string]any{"student_id": sid},
	}), 400, 400)
}

// req 2: borrow decrements stock; good/damaged restore full; lost does not restore.
func TestReturnStockSemantics(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 10)

	// borrow 3 -> stock 7
	bid1 := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 3})
	if s := equipStock(t, a, eid); s != 7 {
		t.Fatalf("after borrow stock=%d want 7", s)
	}
	// good return restores 3 -> stock 10
	rr := returnEquip(a, "admin", bid1, map[string]any{"condition": "good"})
	assertDone(t, rr)
	if s := equipStock(t, a, eid); s != 10 {
		t.Fatalf("after good return stock=%d want 10", s)
	}

	// borrow 4 -> stock 6
	bid2 := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 4})
	if s := equipStock(t, a, eid); s != 6 {
		t.Fatalf("after borrow stock=%d want 6", s)
	}
	// damaged return restores 4 -> stock 10, creates compensation
	rr = returnEquip(a, "admin", bid2, map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": 100}})
	assertDone(t, rr)
	if s := equipStock(t, a, eid); s != 10 {
		t.Fatalf("after damaged return stock=%d want 10", s)
	}
	if n := compCount(t, a, bid2); n != 1 {
		t.Fatalf("after damaged return comps=%d want 1", n)
	}

	// borrow 5 -> stock 5
	bid3 := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 5})
	if s := equipStock(t, a, eid); s != 5 {
		t.Fatalf("after borrow stock=%d want 5", s)
	}
	// lost return does NOT restore -> stock stays 5, creates compensation
	rr = returnEquip(a, "admin", bid3, map[string]any{"condition": "lost", "compensation": map[string]any{"amount": 200}})
	assertDone(t, rr)
	if s := equipStock(t, a, eid); s != 5 {
		t.Fatalf("after lost return stock=%d want 5 (no restore)", s)
	}
	if n := compCount(t, a, bid3); n != 1 {
		t.Fatalf("after lost return comps=%d want 1", n)
	}
}

// req 2: duplicate return (sequential) only succeeds once.
func TestDuplicateReturnSequential(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 2})

	rr := returnEquip(a, "admin", bid, map[string]any{"condition": "good"})
	assertDone(t, rr)

	// second return -> 409 already_returned
	rr = returnEquip(a, "admin", bid, map[string]any{"condition": "good"})
	expectCode(t, rr, 409, 409)
	if msg := messageOf(t, rr); msg != "already_returned" {
		t.Fatalf("second return message=%q", msg)
	}
	if s := equipStock(t, a, eid); s != 5 {
		t.Fatalf("stock after duplicate return=%d want 5", s)
	}
}

// req 2: duplicate return (concurrent) — exactly one succeeds. Run many iterations.
func TestDuplicateReturnConcurrent(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		a := newTestApp(t)
		sid := seedStudent(t, a, "张三")
		eid := seedEquipment(t, a, "万用表", 5)
		bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 2})

		const n = 10
		var wg sync.WaitGroup
		var mu sync.Mutex
		success, conflict := 0, 0
		recorders := make([]*httptestResponse, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				rr := returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": 50}})
				mu.Lock()
				recorders[i] = &httptestResponse{code: rr.Code, body: rr.Body.String()}
				mu.Unlock()
			}(i)
		}
		wg.Wait()

		for _, r := range recorders {
			switch r.code {
			case 200:
				success++
			case 409:
				conflict++
			default:
				t.Fatalf("iter %d unexpected http %d body=%s", iter, r.code, r.body)
			}
		}
		if success != 1 {
			t.Fatalf("iter %d: success=%d want 1 (conflict=%d)", iter, success, conflict)
		}
		if conflict != n-1 {
			t.Fatalf("iter %d: conflict=%d want %d", iter, conflict, n-1)
		}
		// stock restored exactly once: 5 - 2 + 2 = 5
		if s := equipStock(t, a, eid); s != 5 {
			t.Fatalf("iter %d stock=%d want 5", iter, s)
		}
		// exactly one non-deleted compensation
		if c := compCount(t, a, bid); c != 1 {
			t.Fatalf("iter %d comps=%d want 1", iter, c)
		}
	}
}

type httptestResponse struct {
	code int
	body string
}

// req 2: invalid compensation field rolls back return + stock + compensation.
func TestReturnInvalidCompRollsBack(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 2})
	// stock is now 3

	cases := []struct {
		name string
		body map[string]any
	}{
		{"negative amount", map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": -1}}},
		{"non-numeric amount string", map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": "300"}}},
		{"null amount", map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": nil}}},
		{"object amount", map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": map[string]any{"x": 1}}}},
		{"invalid status", map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": 10, "status": "bogus"}}},
		{"note too long", map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": 10, "processing_note": stringOfRunes(301)}}},
	}
	for _, c := range cases {
		rr := returnEquip(a, "admin", bid, c.body)
		if rr.Code != 400 {
			t.Fatalf("%s: expected 400, got %d body=%s", c.name, rr.Code, rr.Body.String())
		}
		// borrow must still be active, stock unchanged (3), no compensation
		if s := borrowStatus(t, a, bid); s != "active" {
			t.Fatalf("%s: borrow status=%q want active", c.name, s)
		}
		if s := equipStock(t, a, eid); s != 3 {
			t.Fatalf("%s: stock=%d want 3", c.name, s)
		}
		if n := compCount(t, a, bid); n != 0 {
			t.Fatalf("%s: comps=%d want 0", c.name, n)
		}
	}

	// after all rollbacks, a valid return still works (state intact)
	rr := returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": 10}})
	assertDone(t, rr)
	if s := equipStock(t, a, eid); s != 5 {
		t.Fatalf("after valid return stock=%d want 5", s)
	}
}

// req 3: negative amount rejected; non-numeric amount not silently 0 (via PATCH).
func TestPatchAmountValidation(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1})
	returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": 10}})
	cid := latestCompID(t, a)

	// negative amount rejected
	expectCode(t, patchComp(a, cid, map[string]any{"amount": -5}), 400, 400)
	// non-numeric amount values rejected (not silently 0)
	for _, v := range []any{"300", nil, map[string]any{"x": 1}, true} {
		rr := patchComp(a, cid, map[string]any{"amount": v})
		expectCode(t, rr, 400, 400)
		// amount must remain 10
		if amt := compAmount(t, a, cid); amt != 10 {
			t.Fatalf("amount for %v became %v want 10", v, amt)
		}
	}
}

func compAmount(t *testing.T, a *app, compID int64) float64 {
	t.Helper()
	var amt float64
	if err := a.db.QueryRow(`SELECT amount FROM damage_compensations WHERE id=?`, compID).Scan(&amt); err != nil {
		t.Fatalf("read amount: %v", err)
	}
	return amt
}

// req 3: integer fields reject floats / non-numbers (no truncation).
func TestIntegerFieldValidation(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)

	// target_id float -> 400 (not truncated)
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": float64(eid) + 0.5,
		"payload": map[string]any{"student_id": sid, "quantity": 1},
	}), 400, 400)

	// target_id string -> 400
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": "1",
		"payload": map[string]any{"student_id": sid, "quantity": 1},
	}), 400, 400)

	// student_id float -> 400
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"student_id": float64(sid) + 0.5, "quantity": 1},
	}), 400, 400)

	// student_id string -> 400
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"student_id": "1", "quantity": 1},
	}), 400, 400)

	// quantity float -> 400
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"student_id": sid, "quantity": 2.9},
	}), 400, 400)

	// quantity zero/negative -> 400
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"student_id": sid, "quantity": 0},
	}), 400, 400)
	expectCode(t, do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"student_id": sid, "quantity": -1},
	}), 400, 400)

	// delta float -> 400 (adjust_stock)
	expectCode(t, do(a, http.MethodPost, "/api/actions/adjust_stock", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"delta": 1.5},
	}), 400, 400)
	// delta string -> 400
	expectCode(t, do(a, http.MethodPost, "/api/actions/adjust_stock", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"delta": "2"},
	}), 400, 400)

	// stock must be unchanged after all failed borrows
	if s := equipStock(t, a, eid); s != 5 {
		t.Fatalf("stock=%d want 5 (no borrow should have applied)", s)
	}
}

// req 3: dates must be strict YYYY-MM-DD and actual return date reasonable.
func TestDateValidation(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)

	// expected_return_date invalid format / non-string
	for _, d := range []any{"2026-8-1", "2026/08/01", "not-a-date", "2026-02-30", 20260901, nil} {
		rr := do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
			"actor": "admin", "target_id": eid,
			"payload": map[string]any{"student_id": sid, "quantity": 1, "expected_return_date": d},
		})
		expectCode(t, rr, 400, 400)
	}

	// expected_return_date earlier than today -> 400
	rr := do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": "admin", "target_id": eid,
		"payload": map[string]any{"student_id": sid, "quantity": 1, "expected_return_date": "2020-01-01"},
	})
	expectCode(t, rr, 400, 400)

	// valid borrow with borrow_date today
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1, "borrow_date": "2026-08-15"})

	// actual_return_date invalid format
	for _, d := range []any{"2026-8-15", "2026/08/15", "garbage", "2026-13-01"} {
		rr := returnEquip(a, "admin", bid, map[string]any{"condition": "good", "actual_return_date": d})
		expectCode(t, rr, 400, 400)
		if s := borrowStatus(t, a, bid); s != "active" {
			t.Fatalf("date %v: borrow status=%q want active", d, s)
		}
	}
	// actual_return_date earlier than borrow_date -> 400
	rr = returnEquip(a, "admin", bid, map[string]any{"condition": "good", "actual_return_date": "2026-08-14"})
	expectCode(t, rr, 400, 400)

	// valid return works
	rr = returnEquip(a, "admin", bid, map[string]any{"condition": "good", "actual_return_date": "2026-08-20"})
	assertDone(t, rr)
}

// req 4: processing_note rune count 300 ok / 301 rejected.
func TestProcessingNoteLength(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)

	// exactly 300 runes -> ok
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1})
	rr := returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "compensation": map[string]any{
		"amount": 10, "processing_note": stringOfRunes(300),
	}})
	assertDone(t, rr)
	cid := latestCompID(t, a)

	// PATCH with 301 runes -> rejected; 300 -> ok
	expectCode(t, patchComp(a, cid, map[string]any{"processing_note": stringOfRunes(301)}), 400, 400)
	expectCode(t, patchComp(a, cid, map[string]any{"processing_note": stringOfRunes(300)}), 200, 0)
}

// req 4: four status enums; completed rejects any PATCH.
func TestStatusEnumAndCompleted(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1})
	returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": 10}})
	cid := latestCompID(t, a)

	// invalid status on PATCH -> 400
	expectCode(t, patchComp(a, cid, map[string]any{"status": "bogus"}), 400, 400)

	// valid transitions through all four statuses
	for _, s := range []string{"confirmed", "waived", "pending", "completed"} {
		expectCode(t, patchComp(a, cid, map[string]any{"status": s}), 200, 0)
	}

	// completed now rejects any PATCH (status, amount, note, confirmer)
	for _, body := range []map[string]any{
		{"status": "pending"},
		{"amount": 99},
		{"processing_note": "x"},
		{"responsible_confirmer": "t01"},
	} {
		expectCode(t, patchComp(a, cid, body), 409, 409)
	}
	// still completed
	if s := compStatus(t, a, cid); s != "completed" {
		t.Fatalf("status=%q want completed", s)
	}
}

func compStatus(t *testing.T, a *app, compID int64) string {
	t.Helper()
	var s string
	if err := a.db.QueryRow(`SELECT status FROM damage_compensations WHERE id=?`, compID).Scan(&s); err != nil {
		t.Fatalf("read status: %v", err)
	}
	return s
}

// req 4: PATCH empty body / no modifiable field -> 400.
func TestPatchEmptyNoFields(t *testing.T) {
	a := newTestApp(t)
	sid := seedStudent(t, a, "张三")
	eid := seedEquipment(t, a, "万用表", 5)
	bid := borrowEquip(t, a, "admin", eid, sid, map[string]any{"quantity": 1})
	returnEquip(a, "admin", bid, map[string]any{"condition": "damaged", "compensation": map[string]any{"amount": 10}})
	cid := latestCompID(t, a)

	// empty JSON object
	expectCode(t, patchComp(a, cid, map[string]any{}), 400, 400)
	// only actor (no modifiable fields)
	expectCode(t, patchComp(a, cid, map[string]any{"actor": "admin"}), 400, 400)
	// empty body -> invalid_json 400
	expectCode(t, do(a, http.MethodPatch, "/api/compensations/"+itoa(cid), ""), 400, 400)
}

// req 11: short paths /api and /api/ do not panic.
func TestShortPathsNoPanic(t *testing.T) {
	a := newTestApp(t)
	for _, p := range []string{"/api", "/api/", "/", "/api/unknown", "/xyz"} {
		rr := do(a, http.MethodGet, p, nil)
		if rr.Code != 404 {
			t.Fatalf("path %s: expected 404, got %d", p, rr.Code)
		}
	}
}

// stringOfRunes returns a string of n 'x' runes (ASCII, so n bytes == n runes).
func stringOfRunes(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'x'
	}
	return string(b)
}

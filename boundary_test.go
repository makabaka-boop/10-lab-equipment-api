package main

import (
	"strconv"
	"testing"
)

// TestSubmitRejectsNonIntegerIDs verifies student_id/equipment_id must be positive integers:
// decimals, negatives, and out-of-range values are rejected with 400 rather than silently coerced.
func TestSubmitRejectsNonIntegerIDs(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)

	cases := []struct {
		name string
		body string
	}{
		{"decimal student_id", `{"actor":"s","student_id":` + strconv.FormatFloat(float64(sid)+0.5, 'f', -1, 64) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":1,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"decimal equipment_id", `{"actor":"s","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.FormatFloat(float64(eid)+0.5, 'f', -1, 64) + `,"quantity":1,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"negative student_id", `{"actor":"s","student_id":-5,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":1,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"negative equipment_id", `{"actor":"s","student_id":` + strconv.Itoa(sid) + `,"equipment_id":-3,"quantity":1,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"huge student_id", `{"actor":"s","student_id":99999999999999999999,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":1,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"string student_id", `{"actor":"s","student_id":"1","equipment_id":` + strconv.Itoa(eid) + `,"quantity":1,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
	}
	for _, c := range cases {
		rr := do(a, "borrow_equipment", c.body)
		if rr.Code != 400 {
			t.Fatalf("%s: expected 400, got %d %s", c.name, rr.Code, rr.Body.String())
		}
	}
}

// TestSubmitRejectsNonIntegerQuantity ensures quantity is a strict positive integer:
// 2.5 must not be silently truncated to 2.
func TestSubmitRejectsNonIntegerQuantity(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	cases := []struct {
		name string
		body string
	}{
		{"decimal quantity", `{"actor":"` + studentActor(sid) + `","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":2.5,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"huge quantity", `{"actor":"` + studentActor(sid) + `","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":99999999999999999999,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"string quantity", `{"actor":"` + studentActor(sid) + `","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":"3","purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
	}
	for _, c := range cases {
		rr := do(a, "borrow_equipment", c.body)
		if rr.Code != 400 {
			t.Fatalf("%s: expected 400, got %d %s", c.name, rr.Code, rr.Body.String())
		}
	}
	// Sanity: integer quantity 2 still accepted.
	if rr := submitApp(a, sid, eid, 2, todayPlus(1)); rr.Code != 200 {
		t.Fatalf("integer quantity should be accepted: %d %s", rr.Code, rr.Body.String())
	}
}

// TestSubmitQuantityExceedsAvailable reaffirms quantity must not exceed real available.
func TestSubmitQuantityExceedsAvailable(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 3)
	if rr := submitApp(a, sid, eid, 4, todayPlus(1)); rr.Code != 400 {
		t.Fatalf("quantity>available must be 400: %d %s", rr.Code, rr.Body.String())
	}
	// exactly available is allowed.
	if rr := submitApp(a, sid, eid, 3, todayPlus(1)); rr.Code != 200 {
		t.Fatalf("quantity==available should be accepted: %d %s", rr.Code, rr.Body.String())
	}
}

// TestApproveRejectsNonIntegerApplicationID ensures approve rejects decimal/negative application_id.
func TestApproveRejectsNonIntegerApplicationID(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 1, todayPlus(3))
	cases := []struct {
		name string
		body string
	}{
		{"decimal app_id", `{"approver":"admin","application_id":` + strconv.FormatFloat(float64(appID)+0.5, 'f', -1, 64) + `}`},
		{"negative app_id", `{"approver":"admin","application_id":-1}`},
		{"huge app_id", `{"approver":"admin","application_id":99999999999999999999}`},
	}
	for _, c := range cases {
		rr := do(a, "approve_borrow", c.body)
		if rr.Code != 400 {
			t.Fatalf("%s: expected 400, got %d %s", c.name, rr.Code, rr.Body.String())
		}
	}
	// The valid application is untouched by the rejected attempts.
	if status := appStatus(t, a, appID); status != "pending" {
		t.Fatalf("app should remain pending after invalid approve attempts, got %s", status)
	}
}

// TestRejectRejectsNonIntegerApplicationID ensures reject rejects decimal/negative application_id.
func TestRejectRejectsNonIntegerApplicationID(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 1, todayPlus(3))
	cases := []struct {
		name string
		body string
	}{
		{"decimal app_id", `{"approver":"admin","application_id":` + strconv.FormatFloat(float64(appID)+0.5, 'f', -1, 64) + `,"note":"n"}`},
		{"negative app_id", `{"approver":"admin","application_id":-1,"note":"n"}`},
	}
	for _, c := range cases {
		rr := do(a, "reject_borrow", c.body)
		if rr.Code != 400 {
			t.Fatalf("%s: expected 400, got %d %s", c.name, rr.Code, rr.Body.String())
		}
	}
	if status := appStatus(t, a, appID); status != "pending" {
		t.Fatalf("app should remain pending after invalid reject attempts, got %s", status)
	}
}

// TestReturnRejectsNonIntegerBorrowID ensures return rejects decimal/negative borrow_id.
func TestReturnRejectsNonIntegerBorrowID(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 1, todayPlus(3))
	rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`)
	borrowID := int(dataMap(rr)["borrow_id"].(float64))
	cases := []struct {
		name string
		body string
	}{
		{"decimal borrow_id", `{"actor":"s","borrow_id":` + strconv.FormatFloat(float64(borrowID)+0.5, 'f', -1, 64) + `}`},
		{"negative borrow_id", `{"actor":"s","borrow_id":-1}`},
		{"huge borrow_id", `{"actor":"s","borrow_id":99999999999999999999}`},
	}
	for _, c := range cases {
		rr := do(a, "return_equipment", c.body)
		if rr.Code != 400 {
			t.Fatalf("%s: expected 400, got %d %s", c.name, rr.Code, rr.Body.String())
		}
	}
	// Borrow record untouched: still borrowed.
	if status := borrowStatus(t, a, borrowID); status != "borrowed" {
		t.Fatalf("borrow should remain borrowed after invalid returns, got %s", status)
	}
}

// TestEquipmentStockRejectsInvalidStock ensures create/update equipment reject decimal/negative stock
// rather than silently truncating or fabricating 0.
func TestEquipmentStockRejectsInvalidStock(t *testing.T) {
	a := newTestApp(t)
	// Decimal stock on create -> 400.
	rr := postRec(a, "equipment", `{"name":"万用表","actor":"admin","payload":{"stock":8.5,"category":"电子器材"}}`)
	if rr.Code != 400 {
		t.Fatalf("decimal stock on create should be 400: %d %s", rr.Code, rr.Body.String())
	}
	// Negative stock on create -> 400.
	rr = postRec(a, "equipment", `{"name":"万用表","actor":"admin","payload":{"stock":-3,"category":"电子器材"}}`)
	if rr.Code != 400 {
		t.Fatalf("negative stock on create should be 400: %d %s", rr.Code, rr.Body.String())
	}
	// Valid create.
	rr = postRec(a, "equipment", `{"name":"万用表","actor":"admin","payload":{"stock":4,"category":"电子器材"}}`)
	if rr.Code != 201 {
		t.Fatalf("valid create failed: %d %s", rr.Code, rr.Body.String())
	}
	eid := int(dataMap(rr)["id"].(float64))
	if total := stockTotal(t, a, eid); total != 4 {
		t.Fatalf("expected total 4, got %d", total)
	}
	// Decimal stock on update -> 400.
	rr = patchRec(a, "equipment", eid, `{"name":"万用表","status":"active","payload":{"stock":10.5,"category":"电子器材"}}`)
	if rr.Code != 400 {
		t.Fatalf("decimal stock on update should be 400: %d %s", rr.Code, rr.Body.String())
	}
	// Negative stock on update -> 400.
	rr = patchRec(a, "equipment", eid, `{"name":"万用表","status":"active","payload":{"stock":-1,"category":"电子器材"}}`)
	if rr.Code != 400 {
		t.Fatalf("negative stock on update should be 400: %d %s", rr.Code, rr.Body.String())
	}
	if total := stockTotal(t, a, eid); total != 4 {
		t.Fatalf("total should remain 4 after invalid updates, got %d", total)
	}
}

// TestArchiveNotFoundThenArchived covers the archive (DELETE) handler after it was
// changed to surface the RowsAffected error instead of ignoring it: a missing or
// already-archived id returns 404 not_found, an existing id returns 200 archived,
// and the soft-delete takes effect (detail becomes 404). The RowsAffected error
// path itself is not directly triggerable with the real SQLite driver, so this test
// guards the preserved 404/200 behavior of the refactored function.
func TestArchiveNotFoundThenArchived(t *testing.T) {
	a := newTestApp(t)
	rr := postRec(a, "students", `{"name":"王五","actor":"admin","payload":{"no":"s1003"}}`)
	if rr.Code != 201 {
		t.Fatalf("create student: %d %s", rr.Code, rr.Body.String())
	}
	id := int(dataMap(rr)["id"].(float64))

	// Archiving a non-existent id returns 404, not a silent 200.
	if rr := deleteRec(a, "students", 99999); rr.Code != 404 {
		t.Fatalf("archive missing should be 404: %d %s", rr.Code, rr.Body.String())
	}
	// Archiving the existing record returns 200 archived.
	if rr := deleteRec(a, "students", id); rr.Code != 200 {
		t.Fatalf("archive existing should be 200: %d %s", rr.Code, rr.Body.String())
	}
	// Soft-delete took effect: detail now 404.
	if rr := get(a, "/api/students/"+strconv.Itoa(id)); rr.Code != 404 {
		t.Fatalf("archived record detail should be 404: %d %s", rr.Code, rr.Body.String())
	}
	// Archiving again (already soft-deleted) returns 404.
	if rr := deleteRec(a, "students", id); rr.Code != 404 {
		t.Fatalf("re-archive should be 404: %d %s", rr.Code, rr.Body.String())
	}
}

// TestStatsEmptyDoesNotPanic verifies /api/stats never panics on an empty database
// (guards against nil rows from a failed Query being dereferenced).
func TestStatsEmptyDoesNotPanic(t *testing.T) {
	a := newTestApp(t)
	rr := get(a, "/api/stats")
	if rr.Code != 200 {
		t.Fatalf("stats on empty db should be 200, got %d %s", rr.Code, rr.Body.String())
	}
	d := dataMap(rr)
	if d["pending_applications"] == nil {
		t.Fatal("missing pending_applications")
	}
	if d["pending_applications"].(float64) != 0 {
		t.Fatalf("expected 0 pending, got %v", d["pending_applications"])
	}
	byCat, ok := d["applications_by_category"].([]any)
	if !ok {
		t.Fatal("missing applications_by_category")
	}
	if len(byCat) != 0 {
		t.Fatalf("expected 0 categories, got %d", len(byCat))
	}
	if _, ok := d["records"].([]any); !ok {
		t.Fatal("missing records stats")
	}
}

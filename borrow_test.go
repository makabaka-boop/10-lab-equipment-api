package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

// do is a tiny helper to call an action endpoint with a JSON body.
func do(a *app, action string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/actions/"+action, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	return rr
}

func get(a *app, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	return rr
}

func postRec(a *app, kind, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/"+kind, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	return rr
}

func patchRec(a *app, kind string, id int, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, "/api/"+kind+"/"+strconv.Itoa(id), bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	return rr
}

func deleteRec(a *app, kind string, id int) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodDelete, "/api/"+kind+"/"+strconv.Itoa(id), nil)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	return rr
}

func bodyMap(rr *httptest.ResponseRecorder) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &m)
	return m
}

func dataMap(rr *httptest.ResponseRecorder) map[string]any {
	m := bodyMap(rr)
	if d, ok := m["data"].(map[string]any); ok {
		return d
	}
	return map[string]any{}
}

// seedStudentEquipment creates one active student and one piece of equipment
// with the given stock, returning their ids.
func seedStudentEquipment(t *testing.T, a *app, stock int) (studentID, equipmentID int) {
	t.Helper()
	rr := postRec(a, "students", `{"name":"张三","actor":"admin","payload":{"no":"s1001"}}`)
	if rr.Code != 201 {
		t.Fatalf("create student: %d %s", rr.Code, rr.Body.String())
	}
	studentID = int(dataMap(rr)["id"].(float64))
	rr = postRec(a, "equipment", `{"name":"数字万用表","actor":"admin","payload":{"stock":`+strconv.Itoa(stock)+`,"category":"电子器材"}}`)
	if rr.Code != 201 {
		t.Fatalf("create equipment: %d %s", rr.Code, rr.Body.String())
	}
	equipmentID = int(dataMap(rr)["id"].(float64))
	return studentID, equipmentID
}

func seedSecondStudent(t *testing.T, a *app) (int, int) {
	t.Helper()
	rr := postRec(a, "students", `{"name":"李四","actor":"admin","payload":{"no":"s1002"}}`)
	if rr.Code != 201 {
		t.Fatal(rr.Body.String())
	}
	sid := int(dataMap(rr)["id"].(float64))
	return sid, sid
}

func seedSecondEquipment(t *testing.T, a *app, stock int) int {
	t.Helper()
	rr := postRec(a, "equipment", `{"name":"示波器","actor":"admin","payload":{"stock":`+strconv.Itoa(stock)+`,"category":"测量工具"}}`)
	if rr.Code != 201 {
		t.Fatal(rr.Body.String())
	}
	return int(dataMap(rr)["id"].(float64))
}

func studentActor(id int) string { return "s" + strconv.Itoa(id) }

func submitApp(a *app, studentID, equipmentID, quantity int, date string) *httptest.ResponseRecorder {
	return do(a, "borrow_equipment", `{"actor":"`+studentActor(studentID)+`","student_id":`+strconv.Itoa(studentID)+`,"equipment_id":`+strconv.Itoa(equipmentID)+`,"quantity":`+strconv.Itoa(quantity)+`,"purpose":"课程实验","course_name":"电子线路实验","instructor":"李老师","expected_return_date":"`+date+`"}`)
}

func TestSubmitApplicationDefaultsPending(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	rr := submitApp(a, sid, eid, 2, todayPlus(1))
	if rr.Code != 200 {
		t.Fatalf("submit=%d %s", rr.Code, rr.Body.String())
	}
	d := dataMap(rr)
	if d["approval_status"] != "pending" {
		t.Fatalf("expected pending, got %v", d["approval_status"])
	}
	if d["application_id"] == nil {
		t.Fatal("missing application_id")
	}
}

func TestSubmitValidationMissingFields(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	cases := []struct {
		name string
		body string
	}{
		{"no purpose", `{"actor":"s","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":1,"expected_return_date":"` + todayPlus(1) + `"}`},
		{"no date", `{"actor":"s","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":1,"purpose":"p"}`},
		{"zero quantity", `{"actor":"s","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":0,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"negative quantity", `{"actor":"s","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":-3,"purpose":"p","expected_return_date":"` + todayPlus(1) + `"}`},
		{"bad date", `{"actor":"s","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":1,"purpose":"p","expected_return_date":"not-a-date"}`},
	}
	for _, c := range cases {
		rr := do(a, "borrow_equipment", c.body)
		if rr.Code != 400 {
			t.Fatalf("%s: expected 400, got %d %s", c.name, rr.Code, rr.Body.String())
		}
	}
}

func TestSubmitDateBoundary(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	if rr := submitApp(a, sid, eid, 1, todayPlus(-1)); rr.Code != 400 {
		t.Fatalf("yesterday should be rejected: %d %s", rr.Code, rr.Body.String())
	}
	if rr := submitApp(a, sid, eid, 1, todayPlus(0)); rr.Code != 200 {
		t.Fatalf("today should be accepted: %d %s", rr.Code, rr.Body.String())
	}
}

func TestSubmitQuantityBoundary(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 5)
	if rr := submitApp(a, sid, eid, 5, todayPlus(1)); rr.Code != 200 {
		t.Fatalf("quantity==available should be accepted at submit: %d %s", rr.Code, rr.Body.String())
	}
	sid2, _ := seedSecondStudent(t, a)
	if rr := submitApp(a, sid2, eid, 6, todayPlus(1)); rr.Code != 400 {
		t.Fatalf("quantity>available should be rejected: %d %s", rr.Code, rr.Body.String())
	}
	if rr := submitApp(a, sid2, eid, 5, todayPlus(1)); rr.Code != 200 {
		t.Fatalf("quantity==available for second student should be accepted: %d %s", rr.Code, rr.Body.String())
	}
}

func TestSubmitStudentDisabled(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	if rr := patchRec(a, "students", sid, `{"name":"张三","status":"disabled","payload":{"no":"s1001"}}`); rr.Code != 200 {
		t.Fatalf("disable student: %d %s", rr.Code, rr.Body.String())
	}
	if rr := submitApp(a, sid, eid, 1, todayPlus(1)); rr.Code != 400 {
		t.Fatalf("disabled student submit should be 400: %d %s", rr.Code, rr.Body.String())
	}
}

func TestSubmitStudentNotFound(t *testing.T) {
	a := newTestApp(t)
	_, eid := seedStudentEquipment(t, a, 8)
	if rr := submitApp(a, 99999, eid, 1, todayPlus(1)); rr.Code != 400 {
		t.Fatalf("unknown student should be 400: %d %s", rr.Code, rr.Body.String())
	}
}

func TestDuplicatePendingBlocked(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	if rr := submitApp(a, sid, eid, 1, todayPlus(1)); rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	if rr := submitApp(a, sid, eid, 1, todayPlus(2)); rr.Code != 409 {
		t.Fatalf("duplicate pending should be 409: %d %s", rr.Code, rr.Body.String())
	}
	eid2 := seedSecondEquipment(t, a, 8)
	if rr := submitApp(a, sid, eid2, 1, todayPlus(1)); rr.Code != 200 {
		t.Fatalf("different equipment should be ok: %d %s", rr.Code, rr.Body.String())
	}
}

func TestDuplicatePendingConcurrency(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	var wg sync.WaitGroup
	var ok, fail int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := submitApp(a, sid, eid, 1, todayPlus(1))
			if rr.Code == 200 {
				atomic.AddInt32(&ok, 1)
			} else {
				atomic.AddInt32(&fail, 1)
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("expected exactly 1 successful submit, got %d (fail=%d)", ok, fail)
	}
	if fail != 7 {
		t.Fatalf("expected 7 failed submits, got %d", fail)
	}
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM borrow_applications WHERE student_id=? AND equipment_id=? AND approval_status='pending'`, sid, eid).Scan(&n)
	if n != 1 {
		t.Fatalf("expected 1 pending row, got %d", n)
	}
}

func TestApproveDeductsStockAndCreatesBorrow(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 3, todayPlus(3))
	rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`,"note":"同意"}`)
	if rr.Code != 200 {
		t.Fatalf("approve=%d %s", rr.Code, rr.Body.String())
	}
	d := dataMap(rr)
	if d["approval_status"] != "approved" {
		t.Fatalf("expected approved, got %v", d["approval_status"])
	}
	borrowID := int(d["borrow_id"].(float64))
	if borrowID == 0 {
		t.Fatal("missing borrow_id")
	}
	if avail := stockAvailable(t, a, eid); avail != 5 {
		t.Fatalf("expected available=5, got %d", avail)
	}
}

func TestApproveInsufficientStock(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 2)
	appA := submitAppExpectOK(t, a, sid, eid, 2, todayPlus(3))
	sid2, _ := seedSecondStudent(t, a)
	appB := submitAppExpectOK(t, a, sid2, eid, 2, todayPlus(3))
	if rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appA)+`}`); rr.Code != 200 {
		t.Fatalf("approve A=%d %s", rr.Code, rr.Body.String())
	}
	if rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appB)+`}`); rr.Code != 409 {
		t.Fatalf("approve B should be 409 insufficient: %d %s", rr.Code, rr.Body.String())
	}
	if avail := stockAvailable(t, a, eid); avail != 0 {
		t.Fatalf("expected available=0, got %d", avail)
	}
	if status := appStatus(t, a, appB); status != "pending" {
		t.Fatalf("B should remain pending, got %s", status)
	}
}

func TestApproveConcurrencyStockCompetition(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 1)
	appIDs := []int{submitAppExpectOK(t, a, sid, eid, 1, todayPlus(3))}
	for i := 0; i < 5; i++ {
		s, _ := seedSecondStudent(t, a)
		appIDs = append(appIDs, submitAppExpectOK(t, a, s, eid, 1, todayPlus(3)))
	}
	var wg sync.WaitGroup
	var ok, fail int32
	for _, id := range appIDs {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(id)+`}`)
			if rr.Code == 200 {
				atomic.AddInt32(&ok, 1)
			} else {
				atomic.AddInt32(&fail, 1)
			}
		}(id)
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("expected exactly 1 successful approve, got %d (fail=%d)", ok, fail)
	}
	if avail := stockAvailable(t, a, eid); avail != 0 {
		t.Fatalf("expected available=0 after competition, got %d", avail)
	}
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM borrow_records WHERE equipment_id=?`, eid).Scan(&n)
	if n != 1 {
		t.Fatalf("expected 1 borrow record, got %d", n)
	}
}

func TestApproveDoubleApproveConcurrency(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 1, todayPlus(3))
	var wg sync.WaitGroup
	var ok, fail int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`)
			if rr.Code == 200 {
				atomic.AddInt32(&ok, 1)
			} else {
				atomic.AddInt32(&fail, 1)
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("expected exactly 1 successful approve, got %d", ok)
	}
	if fail != 5 {
		t.Fatalf("expected 5 failed, got %d", fail)
	}
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM borrow_records WHERE application_id=?`, appID).Scan(&n)
	if n != 1 {
		t.Fatalf("expected 1 borrow record, got %d", n)
	}
}

func TestApproveNotPendingAfterReject(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 1, todayPlus(3))
	if rr := do(a, "reject_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`,"note":"用途不符"}`); rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	if rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`); rr.Code != 409 {
		t.Fatalf("approve rejected should be 409: %d %s", rr.Code, rr.Body.String())
	}
}

func TestRejectRequiresReason(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 1, todayPlus(3))
	if rr := do(a, "reject_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`); rr.Code != 400 {
		t.Fatalf("reject without reason should be 400: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(a, "reject_borrow", `{"application_id":`+strconv.Itoa(appID)+`,"note":"原因"}`); rr.Code != 400 {
		t.Fatalf("reject without approver should be 400: %d %s", rr.Code, rr.Body.String())
	}
}

func TestRejectDoesNotDeductStock(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 3, todayPlus(3))
	if rr := do(a, "reject_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`,"note":"不符合规定"}`); rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	if avail := stockAvailable(t, a, eid); avail != 8 {
		t.Fatalf("expected available=8 after reject, got %d", avail)
	}
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM borrow_records WHERE application_id=?`, appID).Scan(&n)
	if n != 0 {
		t.Fatalf("expected 0 borrow records after reject, got %d", n)
	}
	if note := appNote(t, a, appID); note != "不符合规定" {
		t.Fatalf("expected reject reason stored, got %q", note)
	}
}

func TestApproveThenReturnRestoresStock(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 3, todayPlus(3))
	rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`)
	borrowID := int(dataMap(rr)["borrow_id"].(float64))
	if avail := stockAvailable(t, a, eid); avail != 5 {
		t.Fatalf("after approve expected 5, got %d", avail)
	}
	if rr := do(a, "return_equipment", `{"actor":"`+studentActor(sid)+`","borrow_id":`+strconv.Itoa(borrowID)+`,"note":"完好归还"}`); rr.Code != 200 {
		t.Fatalf("return=%d %s", rr.Code, rr.Body.String())
	}
	if avail := stockAvailable(t, a, eid); avail != 8 {
		t.Fatalf("after return expected 8, got %d", avail)
	}
	if status := borrowStatus(t, a, borrowID); status != "returned" {
		t.Fatalf("expected returned, got %s", status)
	}
}

func TestReturnDuplicatePrevented(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 3, todayPlus(3))
	rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`)
	borrowID := int(dataMap(rr)["borrow_id"].(float64))
	if rr := do(a, "return_equipment", `{"actor":"s","borrow_id":`+strconv.Itoa(borrowID)+`}`); rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	if rr := do(a, "return_equipment", `{"actor":"s","borrow_id":`+strconv.Itoa(borrowID)+`}`); rr.Code != 409 {
		t.Fatalf("duplicate return should be 409: %d %s", rr.Code, rr.Body.String())
	}
	if avail := stockAvailable(t, a, eid); avail != 8 {
		t.Fatalf("stock should remain 8 after duplicate return, got %d", avail)
	}
}

func TestReturnDuplicateConcurrency(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 2, todayPlus(3))
	rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`)
	borrowID := int(dataMap(rr)["borrow_id"].(float64))
	var wg sync.WaitGroup
	var ok, fail int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := do(a, "return_equipment", `{"actor":"s","borrow_id":`+strconv.Itoa(borrowID)+`}`)
			if r.Code == 200 {
				atomic.AddInt32(&ok, 1)
			} else {
				atomic.AddInt32(&fail, 1)
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("expected exactly 1 successful return, got %d", ok)
	}
	if avail := stockAvailable(t, a, eid); avail != 8 {
		t.Fatalf("stock should be 8, got %d", avail)
	}
}

func TestReturnNotFound(t *testing.T) {
	a := newTestApp(t)
	if rr := do(a, "return_equipment", `{"actor":"s","borrow_id":99999}`); rr.Code != 404 {
		t.Fatalf("expected 404, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestBorrowsListFilters(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	eid2 := seedSecondEquipment(t, a, 8)
	sid2, _ := seedSecondStudent(t, a)
	app1 := submitAppExpectOK(t, a, sid, eid, 1, "2099-01-01")
	app2 := submitAppExpectOK(t, a, sid2, eid2, 1, "2099-02-02")
	app3 := submitAppExpectOK(t, a, sid, eid2, 1, "2099-03-03")
	approveOK(t, a, app1)
	rejectOK(t, a, app2, "no")
	if items := listItems(a, "?student_id="+strconv.Itoa(sid)); len(items) != 2 {
		t.Fatalf("student filter expected 2, got %d", len(items))
	}
	if items := listItems(a, "?equipment_id="+strconv.Itoa(eid)); len(items) != 1 {
		t.Fatalf("equipment filter expected 1, got %d", len(items))
	}
	pendingItems := listItems(a, "?approval_status=pending")
	if len(pendingItems) != 1 {
		t.Fatalf("pending filter expected 1, got %d", len(pendingItems))
	}
	if int(pendingItems[0]["id"].(float64)) != app3 {
		t.Fatalf("expected app3 pending, got %v", pendingItems[0]["id"])
	}
	if items := listItems(a, "?approval_status=approved"); len(items) != 1 {
		t.Fatalf("approved filter expected 1, got %d", len(items))
	}
	if items := listItems(a, "?expected_return_date=2099-02-02"); len(items) != 1 {
		t.Fatalf("date filter expected 1, got %d", len(items))
	}
	if items := listItems(a, "?student_id="+strconv.Itoa(sid)+"&equipment_id="+strconv.Itoa(eid2)); len(items) != 1 {
		t.Fatalf("combined filter expected 1, got %d", len(items))
	}
}

func TestBorrowsDetailFields(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 4, "2099-05-05")
	rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`,"note":"同意借用"}`)
	borrowID := int(dataMap(rr)["borrow_id"].(float64))
	do(a, "return_equipment", `{"actor":"s","borrow_id":`+strconv.Itoa(borrowID)+`,"note":"完好"}`)

	rr = get(a, "/api/borrows/"+strconv.Itoa(appID))
	if rr.Code != 200 {
		t.Fatalf("detail=%d %s", rr.Code, rr.Body.String())
	}
	d := dataMap(rr)
	checks := map[string]bool{
		"id":                   d["id"] != nil,
		"student_id":           d["student_id"] != nil,
		"student_name":         d["student_name"] == "张三",
		"equipment_id":         d["equipment_id"] != nil,
		"equipment_name":       d["equipment_name"] == "数字万用表",
		"quantity":             d["quantity"] != nil,
		"purpose":              d["purpose"] == "课程实验",
		"course_name":          d["course_name"] == "电子线路实验",
		"instructor":           d["instructor"] == "李老师",
		"expected_return_date": d["expected_return_date"] == "2099-05-05",
		"approval_status":      d["approval_status"] == "approved",
		"approval_note":        d["approval_note"] == "同意借用",
		"approver":             d["approver"] == "admin",
		"approved_at":          d["approved_at"] != nil,
		"borrow_id":            d["borrow_id"] != nil,
	}
	for k, ok := range checks {
		if !ok {
			t.Errorf("detail field %s mismatch: %v", k, d[k])
		}
	}
	borrow, ok := d["borrow"].(map[string]any)
	if !ok {
		t.Fatal("missing borrow info")
	}
	if borrow["status"] != "returned" {
		t.Errorf("expected borrow status returned, got %v", borrow["status"])
	}
	if borrow["returned_at"] == nil {
		t.Error("missing returned_at")
	}
	if borrow["return_note"] != "完好" {
		t.Errorf("return_note mismatch: %v", borrow["return_note"])
	}
}

func TestBorrowsDetailNotFound(t *testing.T) {
	a := newTestApp(t)
	if rr := get(a, "/api/borrows/99999"); rr.Code != 404 {
		t.Fatalf("expected 404, got %d", rr.Code)
	}
}

func TestBorrowsPostNotAllowed(t *testing.T) {
	a := newTestApp(t)
	req := httptest.NewRequest(http.MethodPost, "/api/borrows", bytes.NewBufferString(`{}`))
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != 405 {
		t.Fatalf("expected 405, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestStats(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	eid2 := seedSecondEquipment(t, a, 8) // 测量工具
	sid2, _ := seedSecondStudent(t, a)
	// 电子器材：app1 (pending), app3 (approved); 测量工具：app2 (pending)
	submitAppExpectOK(t, a, sid, eid, 1, "2099-01-01")
	submitAppExpectOK(t, a, sid, eid2, 1, "2099-01-01")
	app3 := submitAppExpectOK(t, a, sid2, eid, 1, "2099-01-02")
	approveOK(t, a, app3)

	rr := get(a, "/api/stats")
	if rr.Code != 200 {
		t.Fatalf("stats=%d %s", rr.Code, rr.Body.String())
	}
	d := dataMap(rr)
	if d["pending_applications"] == nil {
		t.Fatal("missing pending_applications")
	}
	pending := int(d["pending_applications"].(float64))
	if pending != 2 {
		t.Fatalf("expected 2 pending, got %d", pending)
	}
	byCat, ok := d["applications_by_category"].([]any)
	if !ok {
		t.Fatal("missing applications_by_category")
	}
	cats := map[string]int{}
	for _, c := range byCat {
		m := c.(map[string]any)
		cats[m["category"].(string)] = int(m["count"].(float64))
	}
	if cats["电子器材"] != 2 {
		t.Errorf("expected 2 电子器材, got %d", cats["电子器材"])
	}
	if cats["测量工具"] != 1 {
		t.Errorf("expected 1 测量工具, got %d", cats["测量工具"])
	}
	if _, ok := d["records"].([]any); !ok {
		t.Fatal("missing original records stats")
	}
}

func TestStatsShapeUnified(t *testing.T) {
	a := newTestApp(t)
	rr := get(a, "/api/stats")
	m := bodyMap(rr)
	if m["code"] != float64(0) {
		t.Fatalf("expected code 0, got %v", m["code"])
	}
	if m["message"] != "ok" {
		t.Fatalf("expected message ok, got %v", m["message"])
	}
}

func TestEquipmentStockNonNegativeConstraint(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 3)
	appID := submitAppExpectOK(t, a, sid, eid, 3, todayPlus(3))
	approveOK(t, a, appID)
	rr := patchRec(a, "equipment", eid, `{"name":"数字万用表","status":"active","payload":{"stock":1,"category":"电子器材"}}`)
	if rr.Code != 400 {
		t.Fatalf("reducing stock below outstanding borrows should be 400: %d %s", rr.Code, rr.Body.String())
	}
	if total := stockTotal(t, a, eid); total != 3 {
		t.Fatalf("total should remain 3, got %d", total)
	}
}

func TestEquipmentUpdateStockRecompute(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 5)
	appID := submitAppExpectOK(t, a, sid, eid, 2, todayPlus(3))
	approveOK(t, a, appID)
	if avail := stockAvailable(t, a, eid); avail != 3 {
		t.Fatalf("expected 3, got %d", avail)
	}
	if rr := patchRec(a, "equipment", eid, `{"name":"数字万用表","status":"active","payload":{"stock":10,"category":"电子器材"}}`); rr.Code != 200 {
		t.Fatalf("update stock: %d %s", rr.Code, rr.Body.String())
	}
	if avail := stockAvailable(t, a, eid); avail != 8 {
		t.Fatalf("expected 8 after increase, got %d", avail)
	}
	if total := stockTotal(t, a, eid); total != 10 {
		t.Fatalf("expected total 10, got %d", total)
	}
}

func TestApproveDisabledStudent(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	appID := submitAppExpectOK(t, a, sid, eid, 1, todayPlus(3))
	patchRec(a, "students", sid, `{"name":"张三","status":"disabled","payload":{"no":"s1001"}}`)
	if rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`); rr.Code != 409 {
		t.Fatalf("approve disabled student should be 409: %d %s", rr.Code, rr.Body.String())
	}
	if avail := stockAvailable(t, a, eid); avail != 8 {
		t.Fatalf("stock should remain 8, got %d", avail)
	}
	if status := appStatus(t, a, appID); status != "pending" {
		t.Fatalf("app should remain pending, got %s", status)
	}
}

// TestSubmitActorMustMatchStudent verifies that the submit caller must identify
// themselves as the student named in student_id. An empty actor is rejected, and a
// forged actor that does not match the student_id is rejected, so applications
// cannot be created under a false identity and audit logs record the real applicant.
func TestSubmitActorMustMatchStudent(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)

	base := func(actor string) string {
		return `{"actor":"` + actor + `","student_id":` + strconv.Itoa(sid) + `,"equipment_id":` + strconv.Itoa(eid) + `,"quantity":1,"purpose":"课程实验","expected_return_date":"` + todayPlus(1) + `"}`
	}

	// Empty actor must be rejected.
	if rr := do(a, "borrow_equipment", base("")); rr.Code != 400 {
		t.Fatalf("empty actor should be 400: %d %s", rr.Code, rr.Body.String())
	}
	// Forged actor that does not match student_id must be rejected.
	if rr := do(a, "borrow_equipment", base("s999")); rr.Code != 400 {
		t.Fatalf("mismatched actor should be 400: %d %s", rr.Code, rr.Body.String())
	}
	// A different student's actor must not be able to impersonate this student.
	sid2, _ := seedSecondStudent(t, a)
	if rr := do(a, "borrow_equipment", base(studentActor(sid2))); rr.Code != 400 {
		t.Fatalf("another student's actor should be 400: %d %s", rr.Code, rr.Body.String())
	}
	// Matching actor for the named student is accepted.
	if rr := submitApp(a, sid, eid, 1, todayPlus(1)); rr.Code != 200 {
		t.Fatalf("matching actor should be accepted: %d %s", rr.Code, rr.Body.String())
	}
}

// TestApproveExpiredExpectedReturnDate verifies that a pending application whose
// expected_return_date has fallen before the approval day (e.g. after crossing a
// day boundary) cannot be approved, so no borrow record is created that is already
// overdue at creation time. The approval day is simulated by backdating the stored
// expected_return_date, since the server clock cannot be advanced in tests.
func TestApproveExpiredExpectedReturnDate(t *testing.T) {
	a := newTestApp(t)
	sid, eid := seedStudentEquipment(t, a, 8)
	// Submitted today with today as the return date: valid at submit time.
	appID := submitAppExpectOK(t, a, sid, eid, 1, todayPlus(0))
	// Simulate a day passing: the stored expected_return_date is now yesterday.
	if _, err := a.db.Exec(`UPDATE borrow_applications SET expected_return_date=? WHERE id=?`, todayPlus(-1), appID); err != nil {
		t.Fatal(err)
	}

	if rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`); rr.Code != 409 {
		t.Fatalf("approve with expired expected_return_date should be 409: %d %s", rr.Code, rr.Body.String())
	}
	if status := appStatus(t, a, appID); status != "pending" {
		t.Fatalf("app should remain pending, got %s", status)
	}
	if avail := stockAvailable(t, a, eid); avail != 8 {
		t.Fatalf("stock should remain 8, got %d", avail)
	}
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM borrow_records WHERE application_id=?`, appID).Scan(&n)
	if n != 0 {
		t.Fatalf("expected 0 borrow records, got %d", n)
	}
}

// --- helpers ---

func submitAppExpectOK(t *testing.T, a *app, studentID, equipmentID, quantity int, date string) int {
	t.Helper()
	rr := submitApp(a, studentID, equipmentID, quantity, date)
	if rr.Code != 200 {
		t.Fatalf("submit failed: %d %s", rr.Code, rr.Body.String())
	}
	return int(dataMap(rr)["application_id"].(float64))
}

func approveOK(t *testing.T, a *app, appID int) {
	t.Helper()
	rr := do(a, "approve_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`}`)
	if rr.Code != 200 {
		t.Fatalf("approve failed: %d %s", rr.Code, rr.Body.String())
	}
}

func rejectOK(t *testing.T, a *app, appID int, reason string) {
	t.Helper()
	rr := do(a, "reject_borrow", `{"approver":"admin","application_id":`+strconv.Itoa(appID)+`,"note":"`+reason+`"}`)
	if rr.Code != 200 {
		t.Fatalf("reject failed: %d %s", rr.Code, rr.Body.String())
	}
}

func stockAvailable(t *testing.T, a *app, eid int) int {
	t.Helper()
	var v int
	if err := a.db.QueryRow(`SELECT available FROM equipment_stock WHERE equipment_id=?`, eid).Scan(&v); err != nil {
		t.Fatalf("stock query: %v", err)
	}
	return v
}

func stockTotal(t *testing.T, a *app, eid int) int {
	t.Helper()
	var v int
	if err := a.db.QueryRow(`SELECT total FROM equipment_stock WHERE equipment_id=?`, eid).Scan(&v); err != nil {
		t.Fatalf("stock total query: %v", err)
	}
	return v
}

func appStatus(t *testing.T, a *app, appID int) string {
	t.Helper()
	var s string
	if err := a.db.QueryRow(`SELECT approval_status FROM borrow_applications WHERE id=?`, appID).Scan(&s); err != nil {
		t.Fatalf("app status query: %v", err)
	}
	return s
}

func appNote(t *testing.T, a *app, appID int) string {
	t.Helper()
	var s string
	if err := a.db.QueryRow(`SELECT approval_note FROM borrow_applications WHERE id=?`, appID).Scan(&s); err != nil {
		t.Fatalf("app note query: %v", err)
	}
	return s
}

func borrowStatus(t *testing.T, a *app, borrowID int) string {
	t.Helper()
	var s string
	if err := a.db.QueryRow(`SELECT status FROM borrow_records WHERE id=?`, borrowID).Scan(&s); err != nil {
		t.Fatalf("borrow status query: %v", err)
	}
	return s
}

func listItems(a *app, query string) []map[string]any {
	rr := get(a, "/api/borrows"+query)
	d := dataMap(rr)
	items, _ := d["items"].([]any)
	out := []map[string]any{}
	for _, it := range items {
		out = append(out, it.(map[string]any))
	}
	return out
}

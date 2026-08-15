package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// newTestApp returns an app backed by a fresh per-test SQLite file. Each test
// gets an isolated DB so state never leaks between tests.
func newTestApp(t *testing.T) *app {
	t.Helper()
	os.Setenv("DB_PATH", t.TempDir()+"/test.db")
	a, err := newApp()
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { _ = a.db.Close() })
	return a
}

// do dispatches a request against the app and returns the recorded response.
// body may be nil, a JSON-marshalable value, or a raw string (sent as-is).
func do(a *app, method, path string, body any) *httptest.ResponseRecorder {
	var r *http.Request
	switch v := body.(type) {
	case nil:
		r = httptest.NewRequest(method, path, nil)
	case string:
		r = httptest.NewRequest(method, path, bytes.NewReader([]byte(v)))
	case []byte:
		r = httptest.NewRequest(method, path, bytes.NewReader(v))
	default:
		b, _ := json.Marshal(v)
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
	}
	r.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, r)
	return rr
}

// decode parses the response body into a generic map. Fails the test on bad JSON.
func decode(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode body %q: %v", rr.Body.String(), err)
	}
	return m
}

// codeOf extracts the response "code" as an int.
func codeOf(t *testing.T, rr *httptest.ResponseRecorder) int {
	t.Helper()
	return int(decode(t, rr)["code"].(float64))
}

// messageOf extracts the response "message".
func messageOf(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	return decode(t, rr)["message"].(string)
}

// hasData reports whether the response body contains a top-level "data" key.
func hasData(t *testing.T, rr *httptest.ResponseRecorder) bool {
	t.Helper()
	_, ok := decode(t, rr)["data"]
	return ok
}

// assertDone asserts the response is exactly {"code":0,"message":"done"} with no data.
func assertDone(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	m := decode(t, rr)
	if c, _ := m["code"].(float64); c != 0 {
		t.Fatalf("expected code=0, got %v (body=%s)", m["code"], rr.Body.String())
	}
	if msg, _ := m["message"].(string); msg != "done" {
		t.Fatalf("expected message=done, got %q (body=%s)", msg, rr.Body.String())
	}
	if _, ok := m["data"]; ok {
		t.Fatalf("expected no data field, got data=%v (body=%s)", m["data"], rr.Body.String())
	}
	if _, ok := m["errors"]; ok {
		t.Fatalf("expected no errors field, got errors=%v (body=%s)", m["errors"], rr.Body.String())
	}
}

// expectCode asserts the HTTP status and response code match.
func expectCode(t *testing.T, rr *httptest.ResponseRecorder, httpStatus, code int) {
	t.Helper()
	if rr.Code != httpStatus {
		t.Fatalf("expected http %d, got %d (body=%s)", httpStatus, rr.Code, rr.Body.String())
	}
	if c := codeOf(t, rr); c != code {
		t.Fatalf("expected code %d, got %d (body=%s)", code, c, rr.Body.String())
	}
}

// seedStudent creates an active student named name and returns its id.
func seedStudent(t *testing.T, a *app, name string) int64 {
	t.Helper()
	rr := do(a, http.MethodPost, "/api/students", map[string]any{
		"name": name, "actor": "tester", "payload": map[string]any{"student_no": "s" + name},
	})
	expectCode(t, rr, 201, 0)
	return int64(decode(t, rr)["data"].(map[string]any)["id"].(float64))
}

// seedEquipment creates equipment with the given stock and returns its id.
func seedEquipment(t *testing.T, a *app, name string, stock int) int64 {
	t.Helper()
	rr := do(a, http.MethodPost, "/api/equipment", map[string]any{
		"name": name, "actor": "tester", "payload": map[string]any{"stock": stock, "category": "电子器材"},
	})
	expectCode(t, rr, 201, 0)
	return int64(decode(t, rr)["data"].(map[string]any)["id"].(float64))
}

// borrowEquip runs borrow_equipment and returns the created borrow record id.
// extra payload fields (quantity, expected_return_date, ...) may be nil.
func borrowEquip(t *testing.T, a *app, actor string, equipID, studentID int64, extra map[string]any) int64 {
	t.Helper()
	payload := map[string]any{"student_id": studentID}
	for k, v := range extra {
		payload[k] = v
	}
	rr := do(a, http.MethodPost, "/api/actions/borrow_equipment", map[string]any{
		"actor": actor, "target_id": equipID, "payload": payload,
	})
	assertDone(t, rr)
	var id int64
	if err := a.db.QueryRow(`SELECT id FROM records WHERE kind='borrows' ORDER BY id DESC LIMIT 1`).Scan(&id); err != nil {
		t.Fatalf("latest borrow id: %v", err)
	}
	return id
}

// returnEquip runs return_equipment and returns the recorder.
func returnEquip(a *app, actor string, borrowID int64, payload map[string]any) *httptest.ResponseRecorder {
	return do(a, http.MethodPost, "/api/actions/return_equipment", map[string]any{
		"actor": actor, "target_id": borrowID, "payload": payload,
	})
}

// adjustStock runs adjust_stock and returns the recorder.
func adjustStock(a *app, actor string, equipID int64, delta int64) *httptest.ResponseRecorder {
	return do(a, http.MethodPost, "/api/actions/adjust_stock", map[string]any{
		"actor": actor, "target_id": equipID, "payload": map[string]any{"delta": delta},
	})
}

// patchComp runs PATCH on a compensation.
func patchComp(a *app, compID int64, body map[string]any) *httptest.ResponseRecorder {
	path := "/api/compensations/" + itoa(compID)
	return do(a, http.MethodPatch, path, body)
}

// deleteComp runs DELETE on a compensation.
func deleteComp(a *app, compID int64, actor string) *httptest.ResponseRecorder {
	path := "/api/compensations/" + itoa(compID) + "?actor=" + actor
	return do(a, http.MethodDelete, path, nil)
}

// getComp runs GET on a compensation.
func getComp(a *app, compID int64) *httptest.ResponseRecorder {
	return do(a, http.MethodGet, "/api/compensations/"+itoa(compID), nil)
}

// latestCompID returns the most recently created compensation id.
func latestCompID(t *testing.T, a *app) int64 {
	t.Helper()
	var id int64
	if err := a.db.QueryRow(`SELECT id FROM damage_compensations ORDER BY id DESC LIMIT 1`).Scan(&id); err != nil {
		t.Fatalf("latest comp id: %v", err)
	}
	return id
}

// equipStock reads the current stock of an equipment record directly from the DB.
func equipStock(t *testing.T, a *app, equipID int64) int64 {
	t.Helper()
	var payload string
	if err := a.db.QueryRow(`SELECT payload FROM records WHERE kind='equipment' AND id=?`, equipID).Scan(&payload); err != nil {
		t.Fatalf("read equipment: %v", err)
	}
	return num(raw(payload).(map[string]any)["stock"])
}

// borrowStatus reads the status of a borrow record.
func borrowStatus(t *testing.T, a *app, borrowID int64) string {
	t.Helper()
	var s string
	if err := a.db.QueryRow(`SELECT status FROM records WHERE kind='borrows' AND id=?`, borrowID).Scan(&s); err != nil {
		t.Fatalf("read borrow status: %v", err)
	}
	return s
}

// compCount counts non-deleted compensations for a borrow.
func compCount(t *testing.T, a *app, borrowID int64) int {
	t.Helper()
	var n int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM damage_compensations WHERE borrow_id=? AND deleted_at IS NULL`, borrowID).Scan(&n); err != nil {
		t.Fatalf("count comps: %v", err)
	}
	return n
}

// auditNotes returns the audit log note strings for a given kind/target, ordered by id.
func auditNotes(t *testing.T, a *app, targetID int64) []string {
	t.Helper()
	rows, err := a.db.Query(`SELECT note FROM audit_logs WHERE kind='damage_compensations' AND target_id=? ORDER BY id ASC`, targetID)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		out = append(out, n)
	}
	return out
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

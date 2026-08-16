package main

import (
	"net/http"
	"testing"
)

// bugfix 1: /api/actions/mark_damaged existed before the damage-compensation
// iteration (it was present in the `actions` allowlist at commit 781eff4 and simply
// recorded an audit log + returned {"code":0,"message":"done"}). It was dropped from
// the allowlist in commit 12db4f6, so old clients now degrade from a success response
// to {"code":404,"message":"unknown_action"}. Calling it with a valid actor + target_id
// must continue to succeed exactly as before.
func TestMarkDamagedStillSucceeds(t *testing.T) {
	a := newTestApp(t)
	eid := seedEquipment(t, a, "万用表", 5)

	rr := do(a, http.MethodPost, "/api/actions/mark_damaged", map[string]any{
		"actor": "admin", "target_id": eid, "note": "screen cracked",
	})
	assertDone(t, rr)

	// an audit log row was recorded for the action (original behavior).
	var n int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='mark_damaged' AND kind='action' AND target_id=?`, eid).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if n != 1 {
		t.Fatalf("mark_damaged audit rows=%d want 1", n)
	}
}

// bugfix 1: mark_damaged still validates actor / target_id like the other actions;
// missing actor or a non-positive target_id returns 400, not success.
func TestMarkDamagedValidatesFields(t *testing.T) {
	a := newTestApp(t)
	eid := seedEquipment(t, a, "万用表", 5)

	// missing actor -> 400
	expectCode(t, do(a, http.MethodPost, "/api/actions/mark_damaged", map[string]any{
		"target_id": eid,
	}), 400, 400)
	// missing target_id -> 400
	expectCode(t, do(a, http.MethodPost, "/api/actions/mark_damaged", map[string]any{
		"actor": "admin",
	}), 400, 400)
	// target_id must be a positive integer (float rejected, no truncation)
	expectCode(t, do(a, http.MethodPost, "/api/actions/mark_damaged", map[string]any{
		"actor": "admin", "target_id": float64(eid) + 0.5,
	}), 400, 400)
}

// bugfix 2: a completed compensation record is immutable — "已完成赔偿记录不可再次修改".
// PATCH is already blocked; DELETE (soft delete) must also be blocked, otherwise the
// record silently disappears from detail / list / compensation stats, violating the
// immutability constraint. DELETE on a completed record must be rejected with the same
// 409 compensation_completed error used by PATCH, and the row must remain undeleted.
func TestDeleteCompletedRejected(t *testing.T) {
	a := newTestApp(t)
	cid := makeComp(t, a, 40)
	expectCode(t, patchComp(a, cid, map[string]any{"status": "completed"}), 200, 0)

	// DELETE on completed must be rejected, not 200.
	expectCode(t, deleteComp(a, cid, "admin"), 409, 409)
	if msg := messageOf(t, deleteComp(a, cid, "admin")); msg != "compensation_completed" {
		t.Fatalf("delete completed message=%q want compensation_completed", msg)
	}

	// row must NOT be soft-deleted and must still be visible.
	var deletedAt *string
	if err := a.db.QueryRow(`SELECT deleted_at FROM damage_compensations WHERE id=?`, cid).Scan(&deletedAt); err != nil {
		t.Fatalf("row missing: %v", err)
	}
	if deletedAt != nil {
		t.Fatalf("completed comp was soft-deleted (deleted_at=%v)", *deletedAt)
	}
	expectCode(t, getComp(a, cid), 200, 0)

	// it must still appear in the list and in stats amount total.
	rr := do(a, http.MethodGet, "/api/compensations", nil)
	items := decode(t, rr)["data"].(map[string]any)["items"].([]any)
	found := false
	for _, it := range items {
		if int64(it.(map[string]any)["id"].(float64)) == cid {
			found = true
		}
	}
	if !found {
		t.Fatalf("completed comp disappeared from list after rejected delete")
	}
	// completed amount (40) is not waived, so it counts in amount total.
	rr = do(a, http.MethodGet, "/api/stats", nil)
	if decode(t, rr)["data"].(map[string]any)["compensation_amount_total"].(float64) != 40 {
		t.Fatalf("completed comp amount disappeared from stats after rejected delete")
	}
}

// bugfix 2: non-completed records (pending/confirmed/waived) can still be soft-deleted;
// only completed is locked. Guards against over-blocking the delete path.
func TestDeleteNonCompletedStillAllowed(t *testing.T) {
	for _, status := range []string{"pending", "confirmed", "waived"} {
		a := newTestApp(t)
		cid := makeComp(t, a, 25)
		if status != "pending" {
			expectCode(t, patchComp(a, cid, map[string]any{"status": status}), 200, 0)
		}
		expectCode(t, deleteComp(a, cid, "admin"), 200, 0)
		expectCode(t, getComp(a, cid), 404, 404)
	}
}

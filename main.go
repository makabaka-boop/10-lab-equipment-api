package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	serviceName = "lab equipment api"
	port        = "8115"
	defaultDB   = "/data/equipment.db"
)

var resources = map[string]bool{"students": true, "categories": true, "equipment": true, "borrows": true, "inspection_logs": true}
var actions = map[string]bool{"borrow_equipment": true, "return_equipment": true, "mark_damaged": true, "adjust_stock": true}
var seedKind = "categories"
var seeds = []string{"测量工具", "电子器材", "安全防护"}

type app struct{ db *sql.DB }
type resp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
	// Maintenance is kept outside data so the original stats data array remains
	// compatible with existing clients.
	Maintenance any      `json:"maintenance,omitempty"`
	Errors      []string `json:"errors,omitempty"`
}

func main() {
	a, err := newApp()
	if err != nil {
		log.Fatal(err)
	}
	defer a.db.Close()
	log.Printf("service=%q port=%s", serviceName, port)
	log.Fatal(http.ListenAndServe(":"+port, a))
}

func newApp() (*app, error) {
	p := getenv("DB_PATH", defaultDB)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+p+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	a := &app{db: db}
	return a, a.migrate()
}

func (a *app) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS records(id INTEGER PRIMARY KEY AUTOINCREMENT,kind TEXT NOT NULL,name TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'active',payload TEXT NOT NULL DEFAULT '{}',deleted_at TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE IF NOT EXISTS audit_logs(id INTEGER PRIMARY KEY AUTOINCREMENT,actor TEXT NOT NULL,action TEXT NOT NULL,kind TEXT,target_id INTEGER,note TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE IF NOT EXISTS maintenance_plans(id INTEGER PRIMARY KEY AUTOINCREMENT,equipment_id INTEGER NOT NULL,cycle_days INTEGER NOT NULL,last_maintenance_date TEXT NOT NULL,next_maintenance_date TEXT NOT NULL,responsible_person TEXT NOT NULL DEFAULT '',notes TEXT NOT NULL DEFAULT '',enabled INTEGER NOT NULL DEFAULT 1,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		// At most one enabled maintenance plan per equipment (partial unique index).
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_maintenance_plans_active ON maintenance_plans(equipment_id) WHERE enabled=1`,
	}
	for _, s := range stmts {
		if _, err := a.db.Exec(s); err != nil {
			return err
		}
	}
	for _, n := range seeds {
		_, _ = a.db.Exec(`INSERT INTO records(kind,name,status,payload) SELECT ?,?,'active','{}' WHERE NOT EXISTS(SELECT 1 FROM records WHERE kind=? AND name=? AND deleted_at IS NULL)`, seedKind, n, seedKind, n)
	}
	return nil
}

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf(`method=%s path=%s remote=%s`, r.Method, r.URL.Path, r.RemoteAddr)
	switch {
	case r.URL.Path == "/health":
		write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]string{"service": serviceName}})
	case strings.HasPrefix(r.URL.Path, "/api/stats"):
		a.stats(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/actions/"):
		a.doAction(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		a.records(w, r)
	default:
		write(w, 404, resp{Code: 404, Message: "not_found"})
	}
}

func (a *app) records(w http.ResponseWriter, r *http.Request) {
	parts := split(r.URL.Path)
	if len(parts) < 2 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if parts[1] == "maintenance_plans" {
		a.maintenance(w, r, parts)
		return
	}
	if !resources[parts[1]] {
		write(w, 404, resp{Code: 404, Message: "unknown_resource"})
		return
	}
	kind := parts[1]
	if len(parts) == 2 {
		if r.Method == http.MethodGet {
			a.list(w, r, kind)
			return
		}
		if r.Method == http.MethodPost {
			a.create(w, r, kind)
			return
		}
	}
	if len(parts) == 3 {
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		switch r.Method {
		case http.MethodGet:
			a.detail(w, kind, id)
		case http.MethodPatch:
			a.update(w, r, kind, id)
		case http.MethodDelete:
			a.archive(w, r, kind, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) list(w http.ResponseWriter, r *http.Request, kind string) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	sort := "id DESC"
	if q.Get("sort") == "name" {
		sort = "name ASC"
	}
	where, args := "kind=? AND deleted_at IS NULL", []any{kind}
	if s := q.Get("status"); s != "" {
		where += " AND status=?"
		args = append(args, s)
	}
	if key := q.Get("q"); key != "" {
		where += " AND name LIKE ?"
		args = append(args, "%"+key+"%")
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE %s ORDER BY %s LIMIT ? OFFSET ?`, where, sort), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var k, n, s, p, c, u string
		if err := rows.Scan(&id, &k, &n, &s, &p, &c, &u); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		out = append(out, map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u})
	}
	if err := rows.Err(); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) create(w http.ResponseWriter, r *http.Request, kind string) {
	in, errs := readBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	p := encode(in["payload"])
	res, err := a.db.Exec(`INSERT INTO records(kind,name,status,payload) VALUES(?,?,?,?)`, kind, in["name"], value(in["status"], "active"), p)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	a.audit(value(in["actor"], "system"), "create", kind, id, "")
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

func (a *app) detail(w http.ResponseWriter, kind string, id int) {
	row := a.db.QueryRow(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE kind=? AND id=? AND deleted_at IS NULL`, kind, id)
	var k, n, s, p, c, u string
	if err := row.Scan(&id, &k, &n, &s, &p, &c, &u); err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u}})
}

func (a *app) update(w http.ResponseWriter, r *http.Request, kind string, id int) {
	in, errs := readBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	res, err := a.db.Exec(`UPDATE records SET name=?,status=?,payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind=? AND id=? AND deleted_at IS NULL`, in["name"], value(in["status"], "active"), encode(in["payload"]), kind, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	a.audit(value(in["actor"], "system"), "update", kind, int64(id), "")
	write(w, 200, resp{Code: 0, Message: "updated"})
}

func (a *app) archive(w http.ResponseWriter, r *http.Request, kind string, id int) {
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = "system"
	}
	res, _ := a.db.Exec(`UPDATE records SET deleted_at=?,updated_at=CURRENT_TIMESTAMP WHERE kind=? AND id=? AND deleted_at IS NULL`, time.Now().Format(time.RFC3339), kind, id)
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	a.audit(actor, "archive", kind, int64(id), "")
	write(w, 200, resp{Code: 0, Message: "archived"})
}

func (a *app) doAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/actions/")
	if !actions[name] {
		write(w, 404, resp{Code: 404, Message: "unknown_action"})
		return
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	actor, target := value(in["actor"], ""), int64(num(in["target_id"]))
	if actor == "" || target == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor and target_id are required"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, name, "action", target, value(in["note"], "")); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "done"})
}

func (a *app) stats(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(`SELECT kind,status,COUNT(*) FROM records WHERE deleted_at IS NULL GROUP BY kind,status ORDER BY kind`)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	byKind := []map[string]any{}
	for rows.Next() {
		var k, s string
		var c int
		if err := rows.Scan(&k, &s, &c); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		byKind = append(byKind, map[string]any{"kind": k, "status": s, "count": c})
	}
	if err := rows.Err(); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	// Maintenance statistics: only enabled plans whose equipment is not soft-deleted.
	today := time.Now().Format("2006-01-02")
	const maintJoin = `FROM maintenance_plans mp JOIN records e ON e.id=mp.equipment_id AND e.kind='equipment' AND e.deleted_at IS NULL WHERE mp.enabled=1`
	var todayPending, overdue int
	if err := a.db.QueryRow(`SELECT COUNT(*) `+maintJoin+` AND mp.next_maintenance_date=?`, today).Scan(&todayPending); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err := a.db.QueryRow(`SELECT COUNT(*) `+maintJoin+` AND mp.next_maintenance_date<?`, today).Scan(&overdue); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	catRows, err := a.db.Query(`SELECT COALESCE(json_extract(e.payload,'$.category'),'未分类') AS category,COUNT(*) ` + maintJoin + ` GROUP BY category ORDER BY category`)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer catRows.Close()
	byCat := []map[string]any{}
	for catRows.Next() {
		var cat string
		var c int
		if err := catRows.Scan(&cat, &c); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		byCat = append(byCat, map[string]any{"category": cat, "count": c})
	}
	if err := catRows.Err(); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: byKind, Maintenance: map[string]any{
		"today_pending": todayPending,
		"overdue":       overdue,
		"by_category":   byCat,
	}})
}

func (a *app) audit(actor, action, kind string, id int64, note string) {
	_, _ = a.db.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
}

// maintenance dispatches the equipment maintenance plan module under
// /api/maintenance_plans. Plans live in a dedicated table while inspection
// records produced on completion are written to the generic records table
// (kind=inspection_logs), matching the existing inspection_logs resource.
func (a *app) maintenance(w http.ResponseWriter, r *http.Request, parts []string) {
	switch len(parts) {
	case 2:
		switch r.Method {
		case http.MethodGet:
			a.listPlans(w, r)
		case http.MethodPost:
			a.createPlan(w, r)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
	case 3:
		if parts[2] == "pending" {
			if r.Method == http.MethodGet {
				a.pendingPlans(w, r)
				return
			}
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
			return
		}
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		switch r.Method {
		case http.MethodGet:
			a.detailPlan(w, id)
		case http.MethodPatch:
			a.updatePlan(w, r, id)
		case http.MethodDelete:
			a.deletePlan(w, r, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
	case 4:
		if parts[3] == "complete" && r.Method == http.MethodPost {
			id, err := strconv.Atoi(parts[2])
			if err != nil {
				bad(w, "id must be number")
				return
			}
			a.completePlan(w, r, id)
			return
		}
		write(w, 404, resp{Code: 404, Message: "not_found"})
	default:
		write(w, 404, resp{Code: 404, Message: "not_found"})
	}
}

type planInput struct {
	equipmentID         int
	cycleDays           int
	lastMaintenanceDate string
	nextMaintenanceDate string
	responsiblePerson   string
	notes               string
}

func parsePlan(in map[string]any) planInput {
	return planInput{
		equipmentID:         toInt(in["equipment_id"]),
		cycleDays:           toInt(in["cycle_days"]),
		lastMaintenanceDate: value(in["last_maintenance_date"], ""),
		nextMaintenanceDate: value(in["next_maintenance_date"], ""),
		responsiblePerson:   value(in["responsible_person"], ""),
		notes:               value(in["notes"], ""),
	}
}

func validDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// validatePlan returns validation errors for the plan field set. Field-level
// rules (existence, cycle, date ordering, responsible person) are checked here;
// equipment existence and per-equipment uniqueness are checked against the DB.
func validatePlan(p planInput) []string {
	errs := []string{}
	if p.equipmentID <= 0 {
		errs = append(errs, "equipment_id is required")
	}
	if p.cycleDays <= 0 {
		errs = append(errs, "cycle_days must be greater than 0")
	}
	if !validDate(p.lastMaintenanceDate) {
		errs = append(errs, "last_maintenance_date is invalid (YYYY-MM-DD)")
	}
	if !validDate(p.nextMaintenanceDate) {
		errs = append(errs, "next_maintenance_date is invalid (YYYY-MM-DD)")
	}
	if strings.TrimSpace(p.responsiblePerson) == "" {
		errs = append(errs, "responsible_person is required")
	}
	if validDate(p.lastMaintenanceDate) && validDate(p.nextMaintenanceDate) {
		lt, _ := time.Parse("2006-01-02", p.lastMaintenanceDate)
		nt, _ := time.Parse("2006-01-02", p.nextMaintenanceDate)
		if nt.Before(lt) {
			errs = append(errs, "next_maintenance_date must not be earlier than last_maintenance_date")
		}
	}
	return errs
}

func (a *app) createPlan(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"invalid json"}})
		return
	}
	p := parsePlan(in)
	if errs := validatePlan(p); len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	var eqName string
	if err := a.db.QueryRow(`SELECT name FROM records WHERE kind='equipment' AND id=? AND deleted_at IS NULL`, p.equipmentID).Scan(&eqName); err != nil {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"equipment not found"}})
		return
	}
	var count int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM maintenance_plans WHERE equipment_id=? AND enabled=1`, p.equipmentID).Scan(&count); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if count > 0 {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"an enabled maintenance plan already exists for this equipment"}})
		return
	}
	res, err := a.db.Exec(`INSERT INTO maintenance_plans(equipment_id,cycle_days,last_maintenance_date,next_maintenance_date,responsible_person,notes,enabled) VALUES(?,?,?,?,?,?,1)`,
		p.equipmentID, p.cycleDays, p.lastMaintenanceDate, p.nextMaintenanceDate, strings.TrimSpace(p.responsiblePerson), p.notes)
	if err != nil {
		if isUniqueConstraintErr(err) {
			write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"an enabled maintenance plan already exists for this equipment"}})
			return
		}
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	a.audit(value(in["actor"], "system"), "create", "maintenance_plans", id, "")
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

// planSelect are the columns shared by list/detail/pending queries.
const planSelect = `mp.id,mp.equipment_id,e.name,COALESCE(json_extract(e.payload,'$.category'),''),e.status,mp.cycle_days,mp.last_maintenance_date,mp.next_maintenance_date,mp.responsible_person,mp.notes,mp.enabled,mp.created_at,mp.updated_at`

func scanPlan(scan func(...any) error) (map[string]any, error) {
	var id, equipID, cycle, enabled int
	var name, category, status, last, next, owner, notes, created, updated string
	if err := scan(&id, &equipID, &name, &category, &status, &cycle, &last, &next, &owner, &notes, &enabled, &created, &updated); err != nil {
		return nil, err
	}
	return map[string]any{
		"id":                    id,
		"equipment_id":          equipID,
		"equipment_name":        name,
		"category":              category,
		"status":                status,
		"cycle_days":            cycle,
		"last_maintenance_date": last,
		"next_maintenance_date": next,
		"responsible_person":    owner,
		"notes":                 notes,
		"enabled":               enabled == 1,
		"created_at":            created,
		"updated_at":            updated,
	}, nil
}

// listPlans is the default plan listing. It shows every plan (enabled or not)
// for equipment that has not been soft-deleted.
func (a *app) listPlans(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	where := "e.kind='equipment' AND e.deleted_at IS NULL"
	args := []any{}
	switch s := q.Get("enabled"); s {
	case "true", "1":
		where += " AND mp.enabled=1"
	case "false", "0":
		where += " AND mp.enabled=0"
	}
	if eq := q.Get("equipment_id"); eq != "" {
		where += " AND mp.equipment_id=?"
		args = append(args, toInt(eq))
	}
	if rp := q.Get("responsible_person"); rp != "" {
		where += " AND mp.responsible_person=?"
		args = append(args, rp)
	}
	if cat := q.Get("category"); cat != "" {
		where += " AND json_extract(e.payload,'$.category')=?"
		args = append(args, cat)
	}
	if st := q.Get("status"); st != "" {
		where += " AND e.status=?"
		args = append(args, st)
	}
	if key := q.Get("q"); key != "" {
		where += " AND e.name LIKE ?"
		args = append(args, "%"+key+"%")
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT %s FROM maintenance_plans mp JOIN records e ON e.id=mp.equipment_id WHERE %s ORDER BY mp.next_maintenance_date ASC LIMIT ? OFFSET ?`, planSelect, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		item, err := scanPlan(rows.Scan)
		if err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

// pendingPlans returns plans whose next maintenance is due on or before the
// given date (default today). Filters: category, responsible_person, status.
func (a *app) pendingPlans(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	threshold := value(q.Get("date"), time.Now().Format("2006-01-02"))
	if !validDate(threshold) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"date is invalid (YYYY-MM-DD)"}})
		return
	}
	where := "e.kind='equipment' AND e.deleted_at IS NULL AND mp.enabled=1 AND mp.next_maintenance_date <= ?"
	args := []any{threshold}
	if rp := q.Get("responsible_person"); rp != "" {
		where += " AND mp.responsible_person=?"
		args = append(args, rp)
	}
	if cat := q.Get("category"); cat != "" {
		where += " AND json_extract(e.payload,'$.category')=?"
		args = append(args, cat)
	}
	if st := q.Get("status"); st != "" {
		where += " AND e.status=?"
		args = append(args, st)
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT %s FROM maintenance_plans mp JOIN records e ON e.id=mp.equipment_id WHERE %s ORDER BY mp.next_maintenance_date ASC LIMIT ? OFFSET ?`, planSelect, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		item, err := scanPlan(rows.Scan)
		if err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		item["overdue"] = item["next_maintenance_date"].(string) < threshold
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size, "date": threshold}})
}

func (a *app) detailPlan(w http.ResponseWriter, id int) {
	row := a.db.QueryRow(fmt.Sprintf(`SELECT %s FROM maintenance_plans mp JOIN records e ON e.id=mp.equipment_id AND e.kind='equipment' AND e.deleted_at IS NULL WHERE mp.id=?`, planSelect), id)
	item, err := scanPlan(row.Scan)
	if err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: item})
}

func (a *app) updatePlan(w http.ResponseWriter, r *http.Request, id int) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"invalid json"}})
		return
	}
	var equipID, cycle, enabled int
	var last, next, owner, notes string
	err := a.db.QueryRow(`SELECT mp.equipment_id,mp.cycle_days,mp.last_maintenance_date,mp.next_maintenance_date,mp.responsible_person,mp.notes,mp.enabled FROM maintenance_plans mp JOIN records e ON e.id=mp.equipment_id AND e.kind='equipment' AND e.deleted_at IS NULL WHERE mp.id=?`, id).Scan(&equipID, &cycle, &last, &next, &owner, &notes, &enabled)
	if err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	p := planInput{equipID, cycle, last, next, owner, notes}
	if v, ok := in["cycle_days"]; ok {
		p.cycleDays = toInt(v)
	}
	if v, ok := in["last_maintenance_date"]; ok {
		p.lastMaintenanceDate = value(v, "")
	}
	if v, ok := in["next_maintenance_date"]; ok {
		p.nextMaintenanceDate = value(v, "")
	}
	if v, ok := in["responsible_person"]; ok {
		p.responsiblePerson = value(v, "")
	}
	if v, ok := in["notes"]; ok {
		p.notes = value(v, "")
	}
	newEnabled := enabled
	if v, ok := in["enabled"]; ok {
		newEnabled = boolToInt(v)
	}
	// equipment_id is immutable; keep the loaded value for uniqueness checks.
	p.equipmentID = equipID
	if errs := validatePlan(p); len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if newEnabled == 1 {
		var count int
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM maintenance_plans WHERE equipment_id=? AND enabled=1 AND id<>?`, equipID, id).Scan(&count); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		if count > 0 {
			write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"an enabled maintenance plan already exists for this equipment"}})
			return
		}
	}
	if _, err = a.db.Exec(`UPDATE maintenance_plans SET cycle_days=?,last_maintenance_date=?,next_maintenance_date=?,responsible_person=?,notes=?,enabled=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		p.cycleDays, p.lastMaintenanceDate, p.nextMaintenanceDate, strings.TrimSpace(p.responsiblePerson), p.notes, newEnabled, id); err != nil {
		if isUniqueConstraintErr(err) {
			write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"an enabled maintenance plan already exists for this equipment"}})
			return
		}
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	a.audit(value(in["actor"], "system"), "update", "maintenance_plans", int64(id), "")
	write(w, 200, resp{Code: 0, Message: "updated"})
}

func (a *app) deletePlan(w http.ResponseWriter, r *http.Request, id int) {
	res, err := a.db.Exec(`DELETE FROM maintenance_plans WHERE id=?`, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = "system"
	}
	a.audit(actor, "delete", "maintenance_plans", int64(id), "")
	write(w, 200, resp{Code: 0, Message: "deleted"})
}

// completePlan performs a maintenance completion in a single transaction: it
// writes an inspection record (kind=inspection_logs) and advances the plan's
// last/next maintenance dates by the configured cycle.
func (a *app) completePlan(w http.ResponseWriter, r *http.Request, id int) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	actor := value(in["actor"], "system")
	note := value(in["note"], "")
	dateStr := value(in["date"], time.Now().Format("2006-01-02"))
	if !validDate(dateStr) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"date is invalid (YYYY-MM-DD)"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	var equipID, cycle int
	var owner, currentLast string
	if err = tx.QueryRow(`SELECT mp.equipment_id,mp.cycle_days,mp.responsible_person,mp.last_maintenance_date FROM maintenance_plans mp JOIN records e ON e.id=mp.equipment_id AND e.kind='equipment' AND e.deleted_at IS NULL WHERE mp.id=? AND mp.enabled=1`, id).Scan(&equipID, &cycle, &owner, &currentLast); err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	// A completion must never move the schedule backwards. Keep this check
	// inside the transaction alongside the update to avoid racing completions.
	currentDate, _ := time.Parse("2006-01-02", currentLast)
	completionDate, _ := time.Parse("2006-01-02", dateStr)
	if completionDate.Before(currentDate) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"date must not be earlier than last_maintenance_date"}})
		return
	}
	newLast := dateStr
	newNext := addDays(dateStr, cycle)
	if _, err = tx.Exec(`UPDATE maintenance_plans SET last_maintenance_date=?,next_maintenance_date=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`, newLast, newNext, id); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	var eqName string
	if err = tx.QueryRow(`SELECT name FROM records WHERE id=? AND kind='equipment'`, equipID).Scan(&eqName); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	payload := map[string]any{"equipment_id": equipID, "plan_id": id, "type": "maintenance", "date": newLast, "responsible_person": owner, "notes": note, "cycle_days": cycle}
	insRes, err := tx.Exec(`INSERT INTO records(kind,name,status,payload) VALUES('inspection_logs',?, 'active', ?)`, eqName, encode(payload))
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	logID, _ := insRes.LastInsertId()
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, "complete_maintenance", "maintenance_plans", id, note); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "done", Data: map[string]any{"plan_id": id, "inspection_log_id": logID, "last_maintenance_date": newLast, "next_maintenance_date": newNext}})
}

func readBody(r *http.Request) (map[string]any, []string) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, []string{"invalid json"}
	}
	errs := []string{}
	if strings.TrimSpace(value(in["name"], "")) == "" {
		errs = append(errs, "name is required")
	}
	if len(value(in["name"], "")) > 80 {
		errs = append(errs, "name too long")
	}
	return in, errs
}

func write(w http.ResponseWriter, status int, v resp) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func bad(w http.ResponseWriter, msg string) {
	write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{msg}})
}
func split(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
func getenv(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func clamp(s string, d, max int) int {
	n, _ := strconv.Atoi(s)
	if n < 1 {
		return d
	}
	if n > max {
		return max
	}
	return n
}
func value(v any, d string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return d
}
func num(v any) int { f, _ := v.(float64); return int(f) }
func toInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(x)
		return n
	}
	return 0
}
func boolToInt(v any) int {
	switch x := v.(type) {
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		if x == "true" || x == "1" {
			return 1
		}
		return 0
	case float64:
		if x != 0 {
			return 1
		}
		return 0
	}
	return 0
}
func addDays(dateStr string, days int) string {
	t, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		return dateStr
	}
	return t.AddDate(0, 0, days).Format("2006-01-02")
}

// isUniqueConstraintErr reports whether err is a SQLite UNIQUE constraint
// violation. The pre-insert/update COUNT check cannot close a check-then-act
// race between concurrent requests; the partial unique index is the source of
// truth, and a violation there must surface as a 409 conflict rather than a
// 500 db_error.
func isUniqueConstraintErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
func raw(s string) any {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return map[string]any{}
	}
	return v
}
func encode(v any) string {
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if errors.Is(err, nil) {
		return string(b)
	}
	return "{}"
}

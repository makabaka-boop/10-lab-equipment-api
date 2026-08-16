package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	serviceName = "lab equipment api"
	port        = "8115"
	defaultDB   = "/data/equipment.db"
	dateLayout  = "2006-01-02"
)

var resources = map[string]bool{"students": true, "categories": true, "equipment": true, "borrows": true, "inspection_logs": true}
var actions = map[string]bool{"borrow_equipment": true, "return_equipment": true, "approve_borrow": true, "reject_borrow": true, "mark_damaged": true, "adjust_stock": true}
var seedKind = "categories"
var seeds = []string{"测量工具", "电子器材", "安全防护"}

type app struct{ db *sql.DB }
type resp struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Data    any      `json:"data,omitempty"`
	Errors  []string `json:"errors,omitempty"`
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
		// 借用审批与用途登记：申请单
		`CREATE TABLE IF NOT EXISTS borrow_applications(id INTEGER PRIMARY KEY AUTOINCREMENT,student_id INTEGER NOT NULL,equipment_id INTEGER NOT NULL,quantity INTEGER NOT NULL CHECK(quantity > 0),purpose TEXT NOT NULL CHECK(purpose <> ''),course_name TEXT NOT NULL DEFAULT '',instructor TEXT NOT NULL DEFAULT '',expected_return_date TEXT NOT NULL,approval_status TEXT NOT NULL DEFAULT 'pending',approval_note TEXT NOT NULL DEFAULT '',approver TEXT NOT NULL DEFAULT '',approved_at TEXT,borrow_id INTEGER,actor TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,CHECK(approval_status IN ('pending','approved','rejected')))`,
		// 同一学生对同一器材只能存在一条待审批申请（并发下由唯一索引保证）
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_pending_app ON borrow_applications(student_id, equipment_id) WHERE approval_status='pending'`,
		// 借用单：审批通过后生成，可按原有逻辑归还
		`CREATE TABLE IF NOT EXISTS borrow_records(id INTEGER PRIMARY KEY AUTOINCREMENT,application_id INTEGER NOT NULL UNIQUE,student_id INTEGER NOT NULL,equipment_id INTEGER NOT NULL,quantity INTEGER NOT NULL CHECK(quantity > 0),expected_return_date TEXT NOT NULL,purpose TEXT NOT NULL DEFAULT '',course_name TEXT NOT NULL DEFAULT '',instructor TEXT NOT NULL DEFAULT '',borrowed_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,returned_at TEXT,return_note TEXT NOT NULL DEFAULT '',status TEXT NOT NULL DEFAULT 'borrowed',actor TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,CHECK(status IN ('borrowed','returned')))`,
		// 器材库存：available 由 CHECK 约束保证不能为负，且不超过 total
		`CREATE TABLE IF NOT EXISTS equipment_stock(equipment_id INTEGER PRIMARY KEY,total INTEGER NOT NULL CHECK(total >= 0),available INTEGER NOT NULL CHECK(available >= 0),CHECK(available <= total))`,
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
	if len(parts) < 2 || !resources[parts[1]] {
		write(w, 404, resp{Code: 404, Message: "unknown_resource"})
		return
	}
	kind := parts[1]
	// borrows 资源按借用审批流程提供列表与详情，不再走通用 CRUD 写入
	if kind == "borrows" {
		a.borrows(w, r, parts)
		return
	}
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
	out := []map[string]any{}
	err := a.querySlice(fmt.Sprintf(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE %s ORDER BY %s LIMIT ? OFFSET ?`, where, sort), args, func(rows *sql.Rows) error {
		var id int
		var k, n, s, p, c, u string
		if err := rows.Scan(&id, &k, &n, &s, &p, &c, &u); err != nil {
			return err
		}
		out = append(out, map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u})
		return nil
	})
	if err != nil {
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
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO records(kind,name,status,payload) VALUES(?,?,?,?)`, kind, in["name"], value(in["status"], "active"), p)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	if kind == "equipment" {
		stock, verr := validateStock(in["payload"])
		if verr != nil {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{verr.Error()}})
			return
		}
		if err := syncStock(tx, id, stock); err != nil {
			if isCheckErr(err) {
				write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"stock must be non-negative and not below outstanding borrows"}})
			} else {
				write(w, 500, resp{Code: 500, Message: "db_error"})
			}
			return
		}
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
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
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE records SET name=?,status=?,payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind=? AND id=? AND deleted_at IS NULL`, in["name"], value(in["status"], "active"), encode(in["payload"]), kind, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if kind == "equipment" {
		stock, verr := validateStock(in["payload"])
		if verr != nil {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{verr.Error()}})
			return
		}
		if err := syncStock(tx, int64(id), stock); err != nil {
			if isCheckErr(err) {
				write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"stock must be non-negative and not below outstanding borrows"}})
			} else {
				write(w, 500, resp{Code: 500, Message: "db_error"})
			}
			return
		}
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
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
	res, err := a.db.Exec(`UPDATE records SET deleted_at=?,updated_at=CURRENT_TIMESTAMP WHERE kind=? AND id=? AND deleted_at IS NULL`, time.Now().Format(time.RFC3339), kind, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n == 0 {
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
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"invalid json"}})
		return
	}
	switch name {
	case "borrow_equipment":
		a.submitApplication(w, in)
		return
	case "approve_borrow":
		a.approveApplication(w, in)
		return
	case "reject_borrow":
		a.rejectApplication(w, in)
		return
	case "return_equipment":
		a.returnBorrow(w, in)
		return
	}
	// mark_damaged / adjust_stock 保持原有审计骨架，不展开为保养/损坏赔偿模块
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

// submitApplication 学生提交借用申请，默认待审批。
func (a *app) submitApplication(w http.ResponseWriter, in map[string]any) {
	studentID, errSt := parseInt(in["student_id"])
	equipmentID, errEq := parseInt(in["equipment_id"])
	quantity, errQty := parseInt(in["quantity"])
	purpose := value(in["purpose"], "")
	courseName := value(in["course_name"], "")
	instructor := value(in["instructor"], "")
	expectedDate := value(in["expected_return_date"], "")
	actor := value(in["actor"], "")

	errs := []string{}
	if errSt != nil || studentID <= 0 {
		errs = append(errs, "student_id must be a positive integer")
	}
	if errEq != nil || equipmentID <= 0 {
		errs = append(errs, "equipment_id must be a positive integer")
	}
	if purpose == "" {
		errs = append(errs, "purpose is required")
	}
	if expectedDate == "" {
		errs = append(errs, "expected_return_date is required")
	}
	if errQty != nil || quantity <= 0 {
		errs = append(errs, "quantity must be a positive integer")
	}
	// actor 必须为本人身份：非空且与 student_id 对应（"s"+student_id），
	// 防止空值或伪造身份为他人创建申请，并保证审计日志记录真实申请人。
	if actor == "" {
		errs = append(errs, "actor is required")
	} else if errSt == nil && studentID > 0 && actor != studentActorOf(studentID) {
		errs = append(errs, "actor does not match student_id")
	}
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	ed, err := time.Parse(dateLayout, expectedDate)
	if err != nil {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"invalid expected_return_date"}})
		return
	}
	td, _ := time.Parse(dateLayout, today())
	if ed.Before(td) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"expected_return_date must not be earlier than today"}})
		return
	}

	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()

	// 学生存在且启用
	var stStatus string
	var stDeleted sql.NullString
	err = tx.QueryRow(`SELECT status, deleted_at FROM records WHERE kind='students' AND id=?`, studentID).Scan(&stStatus, &stDeleted)
	if err == sql.ErrNoRows {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"student not found"}})
		return
	}
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if stDeleted.Valid || stStatus != "active" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"student not found or disabled"}})
		return
	}

	// 器材存在且未归档
	var eqDeleted sql.NullString
	var eqPayload string
	err = tx.QueryRow(`SELECT deleted_at, payload FROM records WHERE kind='equipment' AND id=?`, equipmentID).Scan(&eqDeleted, &eqPayload)
	if err == sql.ErrNoRows {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"equipment not found"}})
		return
	}
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if eqDeleted.Valid {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"equipment not found"}})
		return
	}

	// 确保库存行存在（兼容旧数据），并校验数量不超过可用库存
	available, err := ensureStock(tx, int64(equipmentID), payloadStock(raw(eqPayload)))
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if quantity > available {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"quantity exceeds available stock"}})
		return
	}

	// 插入待审批申请；唯一索引在并发下保证同一学生同一器材仅一条待审批
	res, err := tx.Exec(`INSERT INTO borrow_applications(student_id,equipment_id,quantity,purpose,course_name,instructor,expected_return_date,approval_status,actor) VALUES(?,?,?,?,?,?,?,'pending',?)`, studentID, equipmentID, quantity, purpose, courseName, instructor, expectedDate, actor)
	if err != nil {
		if isUniqueErr(err) {
			write(w, 409, resp{Code: 409, Message: "duplicate_pending_application", Errors: []string{"a pending application already exists for this student and equipment"}})
			return
		}
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	appID, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	a.audit(actor, "submit_application", "borrows", appID, purpose)
	write(w, 200, resp{Code: 0, Message: "done", Data: map[string]any{"application_id": appID, "approval_status": "pending"}})
}

// approveApplication 管理员审批通过：同一事务内校验并扣减库存、生成可归还的借用单。
func (a *app) approveApplication(w http.ResponseWriter, in map[string]any) {
	appID, errApp := parseInt(in["application_id"])
	approver := value(in["approver"], "")
	note := value(in["note"], "")
	if errApp != nil || appID <= 0 || approver == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"application_id and approver are required"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()

	var studentID, equipmentID, quantity int
	var purpose, courseName, instructor, expectedDate string
	err = tx.QueryRow(`SELECT student_id,equipment_id,quantity,purpose,course_name,instructor,expected_return_date FROM borrow_applications WHERE id=? AND approval_status='pending'`, appID).
		Scan(&studentID, &equipmentID, &quantity, &purpose, &courseName, &instructor, &expectedDate)
	if err == sql.ErrNoRows {
		write(w, 409, resp{Code: 409, Message: "application_not_found_or_not_pending", Errors: []string{"application not found or not pending"}})
		return
	}
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}

	// 复核归还日期未过期：跨天后 expected_return_date 可能已早于审批当天，
	// 此时不应通过，以免生成创建时即逾期的借用单。
	ed, err := time.Parse(dateLayout, expectedDate)
	if err != nil {
		write(w, 409, resp{Code: 409, Message: "expected_return_date_passed", Errors: []string{"expected return date is earlier than today"}})
		return
	}
	td, _ := time.Parse(dateLayout, today())
	if ed.Before(td) {
		write(w, 409, resp{Code: 409, Message: "expected_return_date_passed", Errors: []string{"expected return date is earlier than today"}})
		return
	}

	// 复核学生仍启用
	var stStatus string
	var stDeleted sql.NullString
	if err := tx.QueryRow(`SELECT status, deleted_at FROM records WHERE kind='students' AND id=?`, studentID).Scan(&stStatus, &stDeleted); err != nil || stDeleted.Valid || stStatus != "active" {
		write(w, 409, resp{Code: 409, Message: "student_not_active", Errors: []string{"student is disabled or not found"}})
		return
	}
	// 复核器材未归档
	var eqDeleted sql.NullString
	if err := tx.QueryRow(`SELECT deleted_at FROM records WHERE kind='equipment' AND id=?`, equipmentID).Scan(&eqDeleted); err != nil || eqDeleted.Valid {
		write(w, 409, resp{Code: 409, Message: "equipment_not_available", Errors: []string{"equipment is archived or not found"}})
		return
	}

	// 扣减可用库存：available >= quantity 的条件 + CHECK 约束保证不能为负
	ures, err := tx.Exec(`UPDATE equipment_stock SET available=available-? WHERE equipment_id=? AND available>=?`, quantity, equipmentID, quantity)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	n, err := ures.RowsAffected()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n == 0 {
		write(w, 409, resp{Code: 409, Message: "insufficient_stock", Errors: []string{"available stock is not enough"}})
		return
	}

	// 生成借用单；application_id 唯一约束防止同一申请重复审核
	bres, err := tx.Exec(`INSERT INTO borrow_records(application_id,student_id,equipment_id,quantity,expected_return_date,purpose,course_name,instructor,actor) VALUES(?,?,?,?,?,?,?,?,?)`, appID, studentID, equipmentID, quantity, expectedDate, purpose, courseName, instructor, approver)
	if err != nil {
		if isUniqueErr(err) {
			write(w, 409, resp{Code: 409, Message: "application_already_approved", Errors: []string{"application already approved"}})
			return
		}
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	borrowID, _ := bres.LastInsertId()

	// 标记申请通过；条件更新保证同一申请不能重复审核
	ares, err := tx.Exec(`UPDATE borrow_applications SET approval_status='approved',approval_note=?,approver=?,approved_at=CURRENT_TIMESTAMP,borrow_id=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND approval_status='pending'`, note, approver, borrowID, appID)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	an, err := ares.RowsAffected()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if an == 0 {
		write(w, 409, resp{Code: 409, Message: "application_already_processed", Errors: []string{"application already processed"}})
		return
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	a.audit(approver, "approve_borrow", "borrows", int64(appID), note)
	write(w, 200, resp{Code: 0, Message: "done", Data: map[string]any{"application_id": appID, "approval_status": "approved", "borrow_id": borrowID}})
}

// rejectApplication 管理员审批拒绝：必须填写拒绝原因，不扣库存、不生成借用单。
func (a *app) rejectApplication(w http.ResponseWriter, in map[string]any) {
	appID, errApp := parseInt(in["application_id"])
	approver := value(in["approver"], "")
	reason := value(in["note"], "")
	if errApp != nil || appID <= 0 || approver == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"application_id and approver are required"}})
		return
	}
	if reason == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"reject reason is required"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE borrow_applications SET approval_status='rejected',approval_note=?,approver=?,approved_at=CURRENT_TIMESTAMP,updated_at=CURRENT_TIMESTAMP WHERE id=? AND approval_status='pending'`, reason, approver, appID)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n == 0 {
		write(w, 409, resp{Code: 409, Message: "application_not_found_or_not_pending", Errors: []string{"application not found or not pending"}})
		return
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	a.audit(approver, "reject_borrow", "borrows", int64(appID), reason)
	write(w, 200, resp{Code: 0, Message: "done", Data: map[string]any{"application_id": appID, "approval_status": "rejected"}})
}

// returnBorrow 归还已通过的借用单：恢复库存，并防止重复归还。
func (a *app) returnBorrow(w http.ResponseWriter, in map[string]any) {
	borrowID, errBr := parseInt(in["borrow_id"])
	note := value(in["note"], "")
	actor := value(in["actor"], "")
	if errBr != nil || borrowID <= 0 || actor == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"borrow_id and actor are required"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	var equipmentID, quantity int
	var status string
	err = tx.QueryRow(`SELECT equipment_id,quantity,status FROM borrow_records WHERE id=?`, borrowID).Scan(&equipmentID, &quantity, &status)
	if err == sql.ErrNoRows {
		write(w, 404, resp{Code: 404, Message: "not_found", Errors: []string{"borrow record not found"}})
		return
	}
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if status != "borrowed" {
		write(w, 409, resp{Code: 409, Message: "already_returned", Errors: []string{"borrow already returned"}})
		return
	}
	// 条件更新防止重复归还
	res, err := tx.Exec(`UPDATE borrow_records SET status='returned',returned_at=CURRENT_TIMESTAMP,return_note=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND status='borrowed'`, note, borrowID)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n == 0 {
		write(w, 409, resp{Code: 409, Message: "already_returned", Errors: []string{"borrow already returned"}})
		return
	}
	// 恢复库存
	if _, err := tx.Exec(`UPDATE equipment_stock SET available=available+? WHERE equipment_id=?`, quantity, equipmentID); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	a.audit(actor, "return_equipment", "borrows", int64(borrowID), note)
	write(w, 200, resp{Code: 0, Message: "done", Data: map[string]any{"borrow_id": borrowID, "status": "returned"}})
}

// borrows 借用申请列表与详情入口。
func (a *app) borrows(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 2 {
		if r.Method == http.MethodGet {
			a.borrowsList(w, r)
			return
		}
		write(w, 405, resp{Code: 405, Message: "method_not_allowed", Errors: []string{"use POST /api/actions/borrow_equipment to submit an application"}})
		return
	}
	if len(parts) == 3 {
		if r.Method != http.MethodGet {
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
			return
		}
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		a.borrowsDetail(w, id)
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

const borrowListCols = `ba.id,ba.student_id,ba.equipment_id,ba.quantity,ba.purpose,ba.course_name,ba.instructor,ba.expected_return_date,ba.approval_status,ba.approval_note,ba.approver,ba.approved_at,ba.borrow_id,ba.created_at,ba.updated_at,br.id,br.status,br.borrowed_at,br.returned_at,br.return_note`

// scanColumns 顺序与 borrowListCols 完全一致（20 列）。
func scanColumns(rows interface{ Scan(...any) error }) (map[string]any, error) {
	var id, studentID, equipmentID, quantity int
	var purpose, courseName, instructor, expectedDate, approvalStatus, approvalNote, approver, createdAt, updatedAt string
	var approvedAt, brStatus, brBorrowedAt, brReturnedAt, brReturnNote sql.NullString
	var borrowID, brID sql.NullInt64
	if err := rows.Scan(&id, &studentID, &equipmentID, &quantity, &purpose, &courseName, &instructor, &expectedDate, &approvalStatus, &approvalNote, &approver, &approvedAt, &borrowID, &createdAt, &updatedAt, &brID, &brStatus, &brBorrowedAt, &brReturnedAt, &brReturnNote); err != nil {
		return nil, err
	}
	item := map[string]any{
		"id":                   id,
		"student_id":           studentID,
		"equipment_id":         equipmentID,
		"quantity":             quantity,
		"purpose":              purpose,
		"course_name":          courseName,
		"instructor":           instructor,
		"expected_return_date": expectedDate,
		"approval_status":      approvalStatus,
		"approval_note":        approvalNote,
		"approver":             approver,
		"approved_at":          nullStr(approvedAt),
		"borrow_id":            nullInt(borrowID),
		"created_at":           createdAt,
		"updated_at":           updatedAt,
	}
	if brID.Valid {
		item["borrow"] = map[string]any{
			"id":          nullInt(brID),
			"status":      brStatus.String,
			"borrowed_at": brBorrowedAt.String,
			"returned_at": nullStr(brReturnedAt),
			"return_note": brReturnNote.String,
		}
	}
	return item, nil
}

func scanApplication(rows interface{ Scan(...any) error }) map[string]any {
	item, err := scanColumns(rows)
	if err != nil {
		return nil
	}
	return item
}

func (a *app) borrowsList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	where, args := "1=1", []any{}
	if v := q.Get("student_id"); v != "" {
		where += " AND ba.student_id=?"
		args = append(args, atoi(v))
	}
	if v := q.Get("equipment_id"); v != "" {
		where += " AND ba.equipment_id=?"
		args = append(args, atoi(v))
	}
	if v := q.Get("approval_status"); v != "" {
		where += " AND ba.approval_status=?"
		args = append(args, v)
	}
	if v := q.Get("expected_return_date"); v != "" {
		where += " AND ba.expected_return_date=?"
		args = append(args, v)
	}
	args = append(args, size, (page-1)*size)
	out := []map[string]any{}
	err := a.querySlice(fmt.Sprintf(`SELECT %s FROM borrow_applications ba LEFT JOIN borrow_records br ON br.application_id=ba.id WHERE %s ORDER BY ba.id DESC LIMIT ? OFFSET ?`, borrowListCols, where), args, func(rows *sql.Rows) error {
		item, err := scanColumns(rows)
		if err != nil {
			return err
		}
		out = append(out, item)
		return nil
	})
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) borrowsDetail(w http.ResponseWriter, id int) {
	row := a.db.QueryRow(fmt.Sprintf(`SELECT %s,s.name,e.name FROM borrow_applications ba LEFT JOIN borrow_records br ON br.application_id=ba.id LEFT JOIN records s ON s.id=ba.student_id LEFT JOIN records e ON e.id=ba.equipment_id WHERE ba.id=?`, borrowListCols), id)
	var studentID, equipmentID, quantity int
	var purpose, courseName, instructor, expectedDate, approvalStatus, approvalNote, approver, createdAt, updatedAt string
	var approvedAt, brStatus, brBorrowedAt, brReturnedAt, brReturnNote, studentName, equipmentName sql.NullString
	var borrowID, brID sql.NullInt64
	err := row.Scan(&id, &studentID, &equipmentID, &quantity, &purpose, &courseName, &instructor, &expectedDate, &approvalStatus, &approvalNote, &approver, &approvedAt, &borrowID, &createdAt, &updatedAt, &brID, &brStatus, &brBorrowedAt, &brReturnedAt, &brReturnNote, &studentName, &equipmentName)
	if err == sql.ErrNoRows {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	data := map[string]any{
		"id":                   id,
		"student_id":           studentID,
		"student_name":         studentName.String,
		"equipment_id":         equipmentID,
		"equipment_name":       equipmentName.String,
		"quantity":             quantity,
		"purpose":              purpose,
		"course_name":          courseName,
		"instructor":           instructor,
		"expected_return_date": expectedDate,
		"approval_status":      approvalStatus,
		"approval_note":        approvalNote,
		"approver":             approver,
		"approved_at":          nullStr(approvedAt),
		"borrow_id":            nullInt(borrowID),
		"created_at":           createdAt,
		"updated_at":           updatedAt,
	}
	if brID.Valid {
		data["borrow"] = map[string]any{
			"id":          nullInt(brID),
			"status":      brStatus.String,
			"borrowed_at": brBorrowedAt.String,
			"returned_at": nullStr(brReturnedAt),
			"return_note": brReturnNote.String,
		}
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: data})
}

func (a *app) stats(w http.ResponseWriter, r *http.Request) {
	// 原统计内容：各资源按 kind/status 计数
	recs := []map[string]any{}
	if err := a.querySlice(`SELECT kind,status,COUNT(*) FROM records WHERE deleted_at IS NULL GROUP BY kind,status ORDER BY kind`, nil, func(rows *sql.Rows) error {
		var k, s string
		var c int
		if err := rows.Scan(&k, &s, &c); err != nil {
			return err
		}
		recs = append(recs, map[string]any{"kind": k, "status": s, "count": c})
		return nil
	}); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}

	// 待审批数量
	var pending int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM borrow_applications WHERE approval_status='pending'`).Scan(&pending); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}

	// 各分类借用申请数
	catByID := map[int64]string{}
	if err := a.querySlice(`SELECT id, payload FROM records WHERE kind='equipment' AND deleted_at IS NULL`, nil, func(rows *sql.Rows) error {
		var eid int64
		var p string
		if err := rows.Scan(&eid, &p); err != nil {
			return err
		}
		catByID[eid] = payloadCategory(raw(p))
		return nil
	}); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	catCount := map[string]int{}
	if err := a.querySlice(`SELECT equipment_id, COUNT(*) FROM borrow_applications GROUP BY equipment_id`, nil, func(rows *sql.Rows) error {
		var eqID int64
		var c int
		if err := rows.Scan(&eqID, &c); err != nil {
			return err
		}
		cat := catByID[eqID]
		if cat == "" {
			cat = "(uncategorized)"
		}
		catCount[cat] += c
		return nil
	}); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	byCat := []map[string]any{}
	for k, v := range catCount {
		byCat = append(byCat, map[string]any{"category": k, "count": v})
	}
	sort.Slice(byCat, func(i, j int) bool { return byCat[i]["category"].(string) < byCat[j]["category"].(string) })

	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"records":                  recs,
		"pending_applications":     pending,
		"applications_by_category": byCat,
	}})
}

func (a *app) audit(actor, action, kind string, id int64, note string) {
	_, _ = a.db.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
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

// intRange 是 int 在 float64 中可精确表示的安全范围（2 的幂，无精度损失），
// 用作整数边界校验，避免小数、超大数被静默截断。
const intRange = 1 << 53

// parseInt 将 JSON 解码后的数值严格转换为 int：拒绝非数值、小数、NaN/Inf 及超出安全范围的数。
func parseInt(v any) (int, error) {
	f, ok := v.(float64)
	if !ok {
		return 0, errors.New("not a number")
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, errors.New("invalid number")
	}
	if f != math.Trunc(f) {
		return 0, errors.New("not an integer")
	}
	if f < -intRange || f > intRange {
		return 0, errors.New("integer out of range")
	}
	return int(f), nil
}

// num 是 parseInt 的宽松版本：解析失败时返回 0（仅用于读取可信数据或非关键入参）。
func num(v any) int {
	n, _ := parseInt(v)
	return n
}
func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// studentActorOf 是学生身份标识的约定："s"+student_id。
// submitApplication 据此校验 actor 与 student_id 对应，避免伪造身份。
func studentActorOf(studentID int) string { return "s" + strconv.Itoa(studentID) }

// querySlice 执行查询并对每一行调用 scan；返回 Query/Scan/rows.Err 的第一个错误，避免 nil rows panic 与静默丢行。
func (a *app) querySlice(query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := a.db.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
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
func nullStr(s sql.NullString) any {
	if s.Valid {
		return s.String
	}
	return nil
}
func nullInt(s sql.NullInt64) any {
	if s.Valid {
		return s.Int64
	}
	return nil
}
func today() string { return time.Now().Format(dateLayout) }

// payloadStock 从器材 payload 中读取库存（非负）；缺失或为 0 时返回 0。仅用于读取可信数据。
func payloadStock(payload any) int {
	if m, ok := payload.(map[string]any); ok {
		if n := num(m["stock"]); n > 0 {
			return n
		}
	}
	return 0
}

// validateStock 校验器材 payload 中的 stock：必须为非负整数，缺失视为 0。
// 用于创建/更新器材时的入参校验，拒绝小数、负数、NaN 等非法语义。
func validateStock(payload any) (int, error) {
	m, ok := payload.(map[string]any)
	if !ok {
		return 0, nil
	}
	v, present := m["stock"]
	if !present || v == nil {
		return 0, nil
	}
	n, err := parseInt(v)
	if err != nil {
		return 0, errors.New("stock must be an integer")
	}
	if n < 0 {
		return 0, errors.New("stock must be non-negative")
	}
	return n, nil
}

// payloadCategory 从器材 payload 中读取分类名称。
func payloadCategory(payload any) string {
	if m, ok := payload.(map[string]any); ok {
		return value(m["category"], "")
	}
	return ""
}

// syncStock 同步器材库存：total 取 payload.stock，available = total - 在借数量。
// CHECK 约束保证 available>=0 且 available<=total，库存低于在借时更新失败。
func syncStock(tx *sql.Tx, equipmentID int64, stock int) error {
	var active int
	if err := tx.QueryRow(`SELECT COALESCE(SUM(quantity),0) FROM borrow_records WHERE equipment_id=? AND status='borrowed'`, equipmentID).Scan(&active); err != nil {
		return err
	}
	avail := stock - active
	_, err := tx.Exec(`INSERT INTO equipment_stock(equipment_id,total,available) VALUES(?,?,?) ON CONFLICT(equipment_id) DO UPDATE SET total=?, available=?`, equipmentID, stock, avail, stock, avail)
	return err
}

// ensureStock 确保库存行存在（兼容历史器材数据），返回当前可用库存。
func ensureStock(tx *sql.Tx, equipmentID int64, stock int) (int, error) {
	var available int
	err := tx.QueryRow(`SELECT available FROM equipment_stock WHERE equipment_id=?`, equipmentID).Scan(&available)
	if err == sql.ErrNoRows {
		if _, err := tx.Exec(`INSERT INTO equipment_stock(equipment_id,total,available) VALUES(?,?,?)`, equipmentID, stock, stock); err != nil {
			return 0, err
		}
		return stock, nil
	}
	if err != nil {
		return 0, err
	}
	return available, nil
}

func isUniqueErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE")
}

// isCheckErr 判断是否为 CHECK 约束失败（库存越界等），用于区分 400 与 500。
func isCheckErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "CHECK")
}

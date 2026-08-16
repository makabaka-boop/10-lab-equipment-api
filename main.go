package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	serviceName = "lab equipment api"
	port        = "8115"
	defaultDB   = "/data/equipment.db"

	// 赔偿处理备注按 Unicode 字符计的上限
	maxCompNoteRunes = 300
)

var resources = map[string]bool{"students": true, "categories": true, "equipment": true, "borrows": true, "inspection_logs": true}

// mark_damaged 是迭代三之前就存在的动作（原仅记录审计日志并返回 {"code":0,"message":"done"}），
// 不得从 allowlist 中移除，否则旧客户端调用会从成功响应退化为 unknown_action。
var actions = map[string]bool{"borrow_equipment": true, "return_equipment": true, "mark_damaged": true, "adjust_stock": true}

// 赔偿状态枚举：pending 待处理、confirmed 已确认、waived 已减免、completed 已完成
var compStatuses = map[string]bool{"pending": true, "confirmed": true, "waived": true, "completed": true}

// 归还完好状态：good 完好、damaged 损坏、lost 丢失
var returnConditions = map[string]bool{"good": true, "damaged": true, "lost": true}

var seedKind = "categories"
var seeds = []string{"测量工具", "电子器材", "安全防护"}

type app struct{ db *sql.DB }

type resp struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Data    any      `json:"data,omitempty"`
	Errors  []string `json:"errors,omitempty"`
}

// apiErr 携带 HTTP 状态与响应体，供 action / 赔偿处理返回结构化错误。
type apiErr struct {
	status  int
	code    int
	message string
	errors  []string
}

func (e *apiErr) Error() string { return e.message }

func errf(status int, msg string, errs ...string) *apiErr {
	return &apiErr{status: status, code: status, message: msg, errors: errs}
}

// compensation 对应 damage_compensations 表的一行。
type compensation struct {
	ID                   int64   `json:"id"`
	BorrowID             int64   `json:"borrow_id"`
	StudentID            int64   `json:"student_id"`
	StudentName          string  `json:"student_name"`
	EquipmentID          int64   `json:"equipment_id"`
	EquipmentName        string  `json:"equipment_name"`
	Amount               float64 `json:"amount"`
	Status               string  `json:"status"`
	ProcessingNote       string  `json:"processing_note"`
	ResponsibleConfirmer string  `json:"responsible_confirmer"`
	ReturnCondition      string  `json:"return_condition"`
	ReturnDate           string  `json:"return_date"`
	CreatedAt            string  `json:"created_at"`
	UpdatedAt            string  `json:"updated_at"`
}

type scanner interface{ Scan(dest ...any) error }

func scanComp(s scanner) (compensation, error) {
	var c compensation
	err := s.Scan(&c.ID, &c.BorrowID, &c.StudentID, &c.StudentName, &c.EquipmentID,
		&c.EquipmentName, &c.Amount, &c.Status, &c.ProcessingNote, &c.ResponsibleConfirmer,
		&c.ReturnCondition, &c.ReturnDate, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

const compColumns = `id,borrow_id,student_id,student_name,equipment_id,equipment_name,amount,status,processing_note,responsible_confirmer,return_condition,return_date,created_at,updated_at`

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
	db, err := sql.Open("sqlite", "file:"+p+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=journal_mode(WAL)")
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
		`CREATE TABLE IF NOT EXISTS damage_compensations(
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			borrow_id INTEGER NOT NULL,
			student_id INTEGER NOT NULL,
			student_name TEXT NOT NULL DEFAULT '',
			equipment_id INTEGER NOT NULL,
			equipment_name TEXT NOT NULL DEFAULT '',
			amount REAL NOT NULL DEFAULT 0 CHECK(amount >= 0),
			status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','confirmed','waived','completed')),
			processing_note TEXT NOT NULL DEFAULT '',
			responsible_confirmer TEXT NOT NULL DEFAULT '',
			return_condition TEXT NOT NULL CHECK(return_condition IN ('damaged','lost')),
			return_date TEXT NOT NULL DEFAULT '',
			deleted_at TEXT,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY(borrow_id) REFERENCES records(id)
		)`,
		// 同一借用单最多一条未删除赔偿记录
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_damage_comp_borrow ON damage_compensations(borrow_id) WHERE deleted_at IS NULL`,
		`CREATE INDEX IF NOT EXISTS idx_damage_comp_borrow ON damage_compensations(borrow_id)`,
		`CREATE INDEX IF NOT EXISTS idx_damage_comp_filters ON damage_compensations(student_id,equipment_id,status,return_date)`,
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
	if r.URL.Path == "/health" {
		write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]string{"service": serviceName}})
		return
	}
	parts := split(r.URL.Path)
	// /api、/api/ 等无资源段的短路径在此拦截，避免访问 parts[1] 越界 panic。
	if len(parts) < 2 || parts[0] != "api" {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	switch parts[1] {
	case "stats":
		a.stats(w, r)
	case "actions":
		a.doAction(w, r)
	case "compensations":
		a.compensations(w, r, parts)
	default:
		a.records(w, r, parts)
	}
}

func (a *app) records(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) < 2 || !resources[parts[1]] {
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
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		return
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
	id, err := res.LastInsertId()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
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
	data := map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u}
	// 借用单详情展示关联的未删除赔偿记录；读取失败需以 500 暴露，不得伪装成空数组
	if k == "borrows" {
		comps, err := a.compensationsByBorrow(int64(id))
		if err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		data["compensations"] = comps
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: data})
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
	n, err := res.RowsAffected()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n == 0 {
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

// num 把 JSON 解析出的数值（float64）转为 int64，用于读取内部存储的
// 整数字段（如库存）。输入字段的整数校验请用 asInt，避免静默截断小数。
func num(v any) int64 { f, _ := v.(float64); return int64(f) }

// asInt 仅当 v 是 JSON 数值且为整数（无小数部分）时返回该整数与 true；
// 字符串、nil、对象、布尔或带小数的数值（如 2.9）返回 false，避免静默截断。
func asInt(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok {
		return 0, false
	}
	if f != math.Floor(f) {
		return 0, false
	}
	return int64(f), true
}

// asFloat 仅当 v 是 JSON 数值时返回该浮点数与 true；字符串、nil、对象、
// 布尔等非数值返回 false，避免把非数字金额（"300"、null、{}）静默当作 0。
func asFloat(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok
}

// validDate 校验字符串是否为严格的 YYYY-MM-DD 格式且为真实日历日期：
// 长度恰好 10、分隔符位置正确、其余位为数字，且能被 time.Parse 解析（拒绝 02-30 等）。
func validDate(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for i := 0; i < 10; i++ {
		if i == 4 || i == 7 {
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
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
	if err != nil {
		return "{}"
	}
	return string(b)
}

// payloadMap 把任意值规整为 map[string]any：nil/非对象返回空 map，
// 字符串则按 JSON 解析，方便从请求 payload 或 equipment payload 中取字段。
func payloadMap(v any) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	if s, ok := v.(string); ok && s != "" {
		var m map[string]any
		if json.Unmarshal([]byte(s), &m) == nil {
			return m
		}
	}
	return map[string]any{}
}

func utf8RuneCount(s string) int { return utf8.RuneCountInString(s) }

func round2(f float64) float64 { return math.Round(f*100) / 100 }

func round4(f float64) float64 { return math.Round(f*10000) / 10000 }

package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// compensations 路由：列表 / 详情 / 修改 / 软删除。赔偿记录仅在损坏/丢失归还时
// 由 return_equipment 动作创建，故不提供独立创建接口。
func (a *app) compensations(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 2 {
		if r.Method == http.MethodGet {
			a.compList(w, r)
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
			a.compDetail(w, id)
		case http.MethodPatch:
			a.compUpdate(w, r, int64(id))
		case http.MethodDelete:
			a.compDelete(w, r, int64(id))
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

// compList 支持按学生、器材、赔偿状态、归还日期筛选；默认不展示已软删除记录。
func (a *app) compList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)

	where := "deleted_at IS NULL"
	args := []any{}
	if s := q.Get("student_id"); s != "" {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"student_id must be an integer"}})
			return
		}
		where += " AND student_id=?"
		args = append(args, id)
	}
	if s := q.Get("equipment_id"); s != "" {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"equipment_id must be an integer"}})
			return
		}
		where += " AND equipment_id=?"
		args = append(args, id)
	}
	if s := q.Get("student_name"); s != "" {
		where += " AND student_name LIKE ?"
		args = append(args, "%"+s+"%")
	}
	if s := q.Get("equipment_name"); s != "" {
		where += " AND equipment_name LIKE ?"
		args = append(args, "%"+s+"%")
	}
	if s := q.Get("status"); s != "" {
		if !compStatuses[s] {
			write(w, 400, resp{Code: 400, Message: "invalid_status", Errors: []string{"status must be pending, confirmed, waived or completed"}})
			return
		}
		where += " AND status=?"
		args = append(args, s)
	}
	if s := q.Get("return_date"); s != "" {
		if !validDate(s) {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"return_date must be YYYY-MM-DD"}})
			return
		}
		where += " AND return_date=?"
		args = append(args, s)
	}
	if s := q.Get("return_date_from"); s != "" {
		if !validDate(s) {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"return_date_from must be YYYY-MM-DD"}})
			return
		}
		where += " AND return_date>=?"
		args = append(args, s)
	}
	if s := q.Get("return_date_to"); s != "" {
		if !validDate(s) {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"return_date_to must be YYYY-MM-DD"}})
			return
		}
		where += " AND return_date<=?"
		args = append(args, s)
	}

	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT %s FROM damage_compensations WHERE %s ORDER BY id DESC LIMIT ? OFFSET ?`, compColumns, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []compensation{}
	for rows.Next() {
		c, err := scanComp(rows)
		if err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

// compDetail 返回单条赔偿记录（不展示已软删除）。区分「不存在」与「DB 错误」。
func (a *app) compDetail(w http.ResponseWriter, id int) {
	c, err := scanComp(a.db.QueryRow(fmt.Sprintf(`SELECT %s FROM damage_compensations WHERE id=? AND deleted_at IS NULL`, compColumns), id))
	if err != nil {
		if err == sql.ErrNoRows {
			write(w, 404, resp{Code: 404, Message: "not_found"})
			return
		}
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: c})
}

// compUpdate 修改赔偿金额/状态/处理备注/责任确认人；已完成记录不可再次修改。
// 状态更新并发安全：UPDATE 带 status!='completed' 守卫，确保并发完成不会覆盖。
// 每次状态变化写入 audit_logs，note 记录 from_status/to_status。
func (a *app) compUpdate(w http.ResponseWriter, r *http.Request, id int64) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		write(w, 400, resp{Code: 400, Message: "invalid_json", Errors: []string{"invalid json"}})
		return
	}
	actor := value(in["actor"], "system")

	// 先校验入参，校验失败时不开启事务
	newStatus, hasStatus := "", false
	if v, ok := in["status"]; ok {
		newStatus = value(v, "")
		if !compStatuses[newStatus] {
			write(w, 400, resp{Code: 400, Message: "invalid_status", Errors: []string{"status must be pending, confirmed, waived or completed"}})
			return
		}
		hasStatus = true
	}
	var newAmount float64
	hasAmount := false
	if v, ok := in["amount"]; ok {
		am, aok := asFloat(v)
		if !aok {
			write(w, 400, resp{Code: 400, Message: "invalid_amount", Errors: []string{"amount must be a number"}})
			return
		}
		newAmount = am
		if newAmount < 0 {
			write(w, 400, resp{Code: 400, Message: "invalid_amount", Errors: []string{"amount must not be less than 0"}})
			return
		}
		hasAmount = true
	}
	var newNote string
	hasNote := false
	if v, ok := in["processing_note"]; ok {
		newNote = value(v, "")
		if utf8RuneCount(newNote) > maxCompNoteRunes {
			write(w, 400, resp{Code: 400, Message: "note_too_long", Errors: []string{"note must not exceed 300 characters"}})
			return
		}
		hasNote = true
	}
	var newConfirmer string
	hasConfirmer := false
	if v, ok := in["responsible_confirmer"]; ok {
		newConfirmer = value(v, "")
		hasConfirmer = true
	}

	// 无任何可修改字段（仅 actor 或空 body）时拒绝，不当作成功更新
	if !hasStatus && !hasAmount && !hasNote && !hasConfirmer {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"no modifiable fields provided"}})
		return
	}

	ae, dbErr := a.runTx(func(tx *sql.Tx) (*apiErr, error) {
		var curStatus string
		var deletedAt *string
		if err := tx.QueryRow(`SELECT status,deleted_at FROM damage_compensations WHERE id=?`, id).Scan(&curStatus, &deletedAt); err != nil {
			if err == sql.ErrNoRows {
				return errf(404, "not_found", ""), nil
			}
			return nil, err
		}
		if deletedAt != nil {
			return errf(404, "not_found", ""), nil
		}
		if curStatus == "completed" {
			return errf(409, "compensation_completed", "completed compensation cannot be modified"), nil
		}

		oldStatus := curStatus
		finalStatus := oldStatus
		if hasStatus {
			finalStatus = newStatus
		}

		sets := []string{}
		args := []any{}
		if hasStatus {
			sets = append(sets, "status=?")
			args = append(args, finalStatus)
		}
		if hasAmount {
			sets = append(sets, "amount=?")
			args = append(args, newAmount)
		}
		if hasNote {
			sets = append(sets, "processing_note=?")
			args = append(args, newNote)
		}
		if hasConfirmer {
			sets = append(sets, "responsible_confirmer=?")
			args = append(args, newConfirmer)
		}

		if len(sets) > 0 {
			sets = append(sets, "updated_at=CURRENT_TIMESTAMP")
			args = append(args, id)
			// 并发安全守卫：若记录已被并发完成或软删除，则本次更新影响 0 行
			res, err := tx.Exec(fmt.Sprintf(`UPDATE damage_compensations SET %s WHERE id=? AND deleted_at IS NULL AND status!='completed'`, strings.Join(sets, ",")), args...)
			if err != nil {
				return nil, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if n == 0 {
				return errf(409, "compensation_completed", "compensation no longer modifiable"), nil
			}
		}

		// 状态变化才写入审计（创建时的初始状态审计在归还动作中完成）
		if finalStatus != oldStatus {
			auditNote, _ := json.Marshal(map[string]string{"from_status": oldStatus, "to_status": finalStatus})
			if _, err := tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?, 'compensation_status', 'damage_compensations', ?, ?)`, actor, id, string(auditNote)); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if ae != nil {
		write(w, ae.status, resp{Code: ae.code, Message: ae.message, Errors: ae.errors})
		return
	}
	if dbErr != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "updated"})
}

// compDelete 软删除赔偿记录，并写入审计（from_status 为原状态，to_status 为 deleted）。
// 「已完成赔偿记录不可再次修改」同时限制 PATCH 与 DELETE：completed 记录软删除会使
// 记录从详情/列表/赔偿统计中消失，属修改行为，故同样以 409 compensation_completed 拒绝；
// UPDATE 带 status!='completed' 守卫，防止读取后被并发置为 completed 的记录被删除。
func (a *app) compDelete(w http.ResponseWriter, r *http.Request, id int64) {
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = "system"
	}

	ae, dbErr := a.runTx(func(tx *sql.Tx) (*apiErr, error) {
		var curStatus string
		var deletedAt *string
		if err := tx.QueryRow(`SELECT status,deleted_at FROM damage_compensations WHERE id=?`, id).Scan(&curStatus, &deletedAt); err != nil {
			if err == sql.ErrNoRows {
				return errf(404, "not_found", ""), nil
			}
			return nil, err
		}
		if deletedAt != nil {
			return errf(404, "not_found", ""), nil
		}
		if curStatus == "completed" {
			// 「已完成赔偿记录不可再次修改」：DELETE 软删除会改变记录可见性（从详情、
			// 列表、赔偿统计中消失），与 PATCH 同属修改，故对 completed 一并拒绝，
			// 返回与 PATCH 相同的 409 compensation_completed。
			return errf(409, "compensation_completed", "completed compensation cannot be modified"), nil
		}
		// 守卫 status!='completed' 防止并发完成：若记录在读取后被并发置为 completed，
		// 本次软删除影响 0 行，按 completed 不可修改处理。
		res, err := tx.Exec(`UPDATE damage_compensations SET deleted_at=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND deleted_at IS NULL AND status!='completed'`, time.Now().Format(time.RFC3339), id)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			// 0 行：记录在读取后被并发软删除或并发置为 completed。重新读取以区分两者，
			// 避免把「已删除」误报为 completed，或把「已 completed」误报为 not_found。
			var cur2 string
			var del2 *string
			if err := tx.QueryRow(`SELECT status,deleted_at FROM damage_compensations WHERE id=?`, id).Scan(&cur2, &del2); err != nil {
				if err == sql.ErrNoRows {
					return errf(404, "not_found", ""), nil
				}
				return nil, err
			}
			if del2 != nil {
				return errf(404, "not_found", ""), nil
			}
			if cur2 == "completed" {
				return errf(409, "compensation_completed", "compensation no longer modifiable"), nil
			}
			return errf(404, "not_found", ""), nil
		}
		auditNote, _ := json.Marshal(map[string]string{"from_status": curStatus, "to_status": "deleted"})
		if _, err := tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?, 'compensation_delete', 'damage_compensations', ?, ?)`, actor, id, string(auditNote)); err != nil {
			return nil, err
		}
		return nil, nil
	})
	if ae != nil {
		write(w, ae.status, resp{Code: ae.code, Message: ae.message, Errors: ae.errors})
		return
	}
	if dbErr != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "deleted"})
}

// compensationsByBorrow 返回某借用单关联的未软删除赔偿记录，供借用详情展示。
// DB 错误以 error 传播，由调用方决定响应，不得伪装成空数组。
func (a *app) compensationsByBorrow(borrowID int64) ([]compensation, error) {
	rows, err := a.db.Query(fmt.Sprintf(`SELECT %s FROM damage_compensations WHERE borrow_id=? AND deleted_at IS NULL ORDER BY id ASC`, compColumns), borrowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []compensation{}
	for rows.Next() {
		c, err := scanComp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

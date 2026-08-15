package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// isBusy reports whether err is an SQLite "database is locked" (SQLITE_BUSY) error.
// Under WAL, concurrent transactions on the same connection pool can fail to upgrade a
// read lock to a write lock; modernc.org/sqlite's busy_timeout does not always retry such
// lock upgrades. Callers retry the whole transaction on busy.
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "database is locked") || strings.Contains(s, "SQLITE_BUSY")
}

// runTx runs fn inside a fresh transaction, retrying the whole transaction when an
// SQLITE_BUSY error occurs during Begin/body/Commit. Business errors (*apiErr returned by
// fn, e.g. validation/not-found/conflict) are NOT retried; raw DB errors are retried when
// busy, otherwise surfaced as 500. This keeps concurrent duplicate-return /
// concurrent-PATCH stable instead of surfacing spurious 500s.
func (a *app) runTx(fn func(*sql.Tx) (*apiErr, error)) (ae *apiErr, dbErr error) {
	backoff := time.Millisecond
	for attempt := 0; attempt < 50; attempt++ {
		tx, err := a.db.Begin()
		if err != nil {
			if isBusy(err) {
				time.Sleep(backoff)
				if backoff < 20*time.Millisecond {
					backoff += time.Millisecond
				}
				continue
			}
			return nil, err
		}
		ae, err = fn(tx)
		if err != nil {
			tx.Rollback()
			if isBusy(err) {
				time.Sleep(backoff)
				if backoff < 20*time.Millisecond {
					backoff += time.Millisecond
				}
				continue
			}
			return nil, err
		}
		if ae != nil {
			// 业务错误（4xx）：回滚后直接返回，不重试。
			tx.Rollback()
			return ae, nil
		}
		if err := tx.Commit(); err != nil {
			if isBusy(err) {
				time.Sleep(backoff)
				if backoff < 20*time.Millisecond {
					backoff += time.Millisecond
				}
				continue
			}
			return nil, err
		}
		return nil, nil
	}
	return nil, errf(500, "db_busy", "database is locked, try again later")
}

// doAction 调度 borrow/return/adjust_stock 等动作。成功响应严格保持
// {"code":0,"message":"done"}，不附加任何字段（见需求 9）。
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
		write(w, 400, resp{Code: 400, Message: "invalid_json", Errors: []string{"invalid json"}})
		return
	}
	actor := value(in["actor"], "")
	target, targetOk := asInt(in["target_id"])
	if actor == "" || !targetOk || target <= 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor and a positive integer target_id are required"}})
		return
	}

	// 业务逻辑（含重复归还的原子守卫）放在事务体中；SQLITE_BUSY 时整事务重试。
	ae, dbErr := a.runTx(func(tx *sql.Tx) (*apiErr, error) {
		var ae *apiErr
		var err error
		switch name {
		case "borrow_equipment":
			ae, err = a.actBorrow(tx, in, actor, target)
		case "return_equipment":
			ae, err = a.actReturn(tx, in, actor, target)
		case "adjust_stock":
			ae, err = a.actAdjust(tx, in, actor, target)
		}
		if err != nil {
			return nil, err
		}
		if ae != nil {
			return ae, nil
		}
		// 记录动作审计日志（与业务写入在同一事务中）。
		if _, err := tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, name, "action", target, value(in["note"], "")); err != nil {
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
	write(w, 200, resp{Code: 0, Message: "done"})
}

// actBorrow 实现实际借出流程：校验学生启用、预计归还日期不早于当天、
// 可用库存充足、同一学生未归还记录不超过 5 条；事务内扣减库存并创建借用单。
// 返回 (bizErr, dbErr)：bizErr 为业务级 4xx 错误（不重试），dbErr 为数据库错误
// （SQLITE_BUSY 时由 runTx 重试）。
func (a *app) actBorrow(tx *sql.Tx, in map[string]any, actor string, equipmentID int64) (*apiErr, error) {
	p := payloadMap(in["payload"])
	studentID, studentOk := asInt(p["student_id"])
	if !studentOk || studentID <= 0 {
		return errf(400, "validation_failed", "student_id must be a positive integer"), nil
	}
	quantity := int64(1)
	if v, ok := p["quantity"]; ok {
		q, qok := asInt(v)
		if !qok || q < 1 {
			return errf(400, "invalid_quantity", "quantity must be a positive integer"), nil
		}
		quantity = q
	}
	today := time.Now().Format("2006-01-02")
	expected := today
	if v, ok := p["expected_return_date"]; ok {
		s, sok := v.(string)
		if !sok {
			return errf(400, "invalid_return_date", "expected_return_date must be YYYY-MM-DD"), nil
		}
		s = strings.TrimSpace(s)
		if !validDate(s) {
			return errf(400, "invalid_return_date", "expected_return_date must be YYYY-MM-DD"), nil
		}
		expected = s
	}
	if expected < today {
		return errf(400, "invalid_return_date", "expected_return_date must not be earlier than today"), nil
	}
	note := value(p["note"], "")
	borrowDate := value(p["borrow_date"], today)

	// 校验学生存在且启用
	var studentName, studentStatus string
	if err := tx.QueryRow(`SELECT name,status FROM records WHERE kind='students' AND id=? AND deleted_at IS NULL`, studentID).Scan(&studentName, &studentStatus); err != nil {
		if err == sql.ErrNoRows {
			return errf(404, "student_not_found", "student not found"), nil
		}
		return nil, err
	}
	if studentStatus != "active" {
		return errf(400, "student_not_active", "student is not active"), nil
	}

	// 校验器材存在并读取库存
	var eqName, eqPayload string
	if err := tx.QueryRow(`SELECT name,payload FROM records WHERE kind='equipment' AND id=? AND deleted_at IS NULL`, equipmentID).Scan(&eqName, &eqPayload); err != nil {
		if err == sql.ErrNoRows {
			return errf(404, "equipment_not_found", "equipment not found"), nil
		}
		return nil, err
	}
	eqP := payloadMap(raw(eqPayload))
	stock := num(eqP["stock"])
	if stock < quantity {
		return errf(400, "insufficient_stock", "available stock is not enough"), nil
	}

	// 同一学生最多保留 5 条未归还记录
	var activeCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM records WHERE kind='borrows' AND status='active' AND deleted_at IS NULL AND CAST(json_extract(payload,'$.student_id') AS INTEGER)=?`, studentID).Scan(&activeCount); err != nil {
		return nil, err
	}
	if activeCount >= 5 {
		return errf(400, "too_many_active_borrows", "student already has 5 active borrows"), nil
	}

	// 扣减可用库存
	eqP["stock"] = stock - quantity
	if _, err := tx.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND kind='equipment' AND deleted_at IS NULL`, encode(eqP), equipmentID); err != nil {
		return nil, err
	}

	// 创建借用单
	borrowPayload := map[string]any{
		"student_id":           studentID,
		"student_name":         studentName,
		"equipment_id":         equipmentID,
		"equipment_name":       eqName,
		"quantity":             quantity,
		"expected_return_date": expected,
		"borrow_date":          borrowDate,
		"actual_return_date":   "",
		"condition":            "",
		"overdue_days":         0,
		"note":                 note,
	}
	res, err := tx.Exec(`INSERT INTO records(kind,name,status,payload) VALUES('borrows',?, 'active', ?)`, studentName, encode(borrowPayload))
	if err != nil {
		return nil, err
	}
	if _, err := res.RowsAffected(); err != nil {
		return nil, err
	}
	return nil, nil
}

// actReturn 实现实际归还流程：防止重复归还，记录 actual_return_date 与 condition；
// good/damaged 恢复全部库存，lost 不恢复丢失数量；damaged/lost 登记赔偿记录，
// 赔偿金额、状态、处理备注、责任确认人与归还状态/库存更新在同一事务中完成。
func (a *app) actReturn(tx *sql.Tx, in map[string]any, actor string, borrowID int64) (*apiErr, error) {
	p := payloadMap(in["payload"])
	condition := value(p["condition"], "")
	if !returnConditions[condition] {
		return errf(400, "invalid_condition", "condition must be good, damaged or lost"), nil
	}
	today := time.Now().Format("2006-01-02")
	actualReturn := today
	if v, ok := p["actual_return_date"]; ok {
		s, sok := v.(string)
		if !sok {
			return errf(400, "invalid_return_date", "actual_return_date must be YYYY-MM-DD"), nil
		}
		s = strings.TrimSpace(s)
		if !validDate(s) {
			return errf(400, "invalid_return_date", "actual_return_date must be YYYY-MM-DD"), nil
		}
		actualReturn = s
	}
	returnNote := value(p["note"], "")

	// 读取借用单（必须存在且未软删除）
	var bName, bStatus, bPayload string
	if err := tx.QueryRow(`SELECT name,status,payload FROM records WHERE kind='borrows' AND id=? AND deleted_at IS NULL`, borrowID).Scan(&bName, &bStatus, &bPayload); err != nil {
		if err == sql.ErrNoRows {
			return errf(404, "borrow_not_found", "borrow record not found"), nil
		}
		return nil, err
	}
	if bStatus != "active" {
		return errf(409, "already_returned", "borrow record is already returned"), nil
	}

	bP := payloadMap(raw(bPayload))
	studentID := num(bP["student_id"])
	studentName := value(bP["student_name"], bName)
	equipmentID := num(bP["equipment_id"])
	equipmentName := value(bP["equipment_name"], "")
	quantity := num(bP["quantity"])
	if quantity < 1 {
		quantity = 1
	}
	expected := value(bP["expected_return_date"], "")
	// 实际归还日期不得早于借出日期（借用日期合法时才比较）
	if borrowDate := value(bP["borrow_date"], ""); validDate(borrowDate) && actualReturn < borrowDate {
		return errf(400, "invalid_return_date", "actual_return_date must not be earlier than borrow_date"), nil
	}

	// 损坏/丢失：先校验赔偿字段，确保校验失败时不产生任何写入。
	// 赔偿字段可放在 payload.compensation 子对象中，也可直接平铺在 payload 中。
	var compAmount float64
	var compStatus, compNote, confirmer string
	if condition != "good" {
		cp := payloadMap(p["compensation"])
		if len(cp) == 0 {
			cp = p
		}
		// 金额缺省为 0；存在但非数值（字符串/null/对象/布尔）则拒绝，不得静默当作 0
		if amountRaw, ok := cp["amount"]; ok {
			am, aok := asFloat(amountRaw)
			if !aok {
				return errf(400, "invalid_amount", "amount must be a number"), nil
			}
			compAmount = am
			if compAmount < 0 {
				return errf(400, "invalid_amount", "amount must not be less than 0"), nil
			}
		}
		compStatus = value(cp["status"], "pending")
		if !compStatuses[compStatus] {
			return errf(400, "invalid_status", "status must be pending, confirmed, waived or completed"), nil
		}
		compNote = value(cp["processing_note"], "")
		if utf8RuneCount(compNote) > maxCompNoteRunes {
			return errf(400, "note_too_long", "note must not exceed 300 characters"), nil
		}
		confirmer = value(cp["responsible_confirmer"], "")
	}

	// 计算逾期天数
	overdue := 0
	if exp, e1 := time.Parse("2006-01-02", expected); e1 == nil {
		if act, e2 := time.Parse("2006-01-02", actualReturn); e2 == nil && act.After(exp) {
			overdue = int(act.Sub(exp).Hours() / 24)
		}
	}

	// 更新借用单 payload
	bP["actual_return_date"] = actualReturn
	bP["condition"] = condition
	bP["overdue_days"] = overdue
	bP["return_note"] = returnNote
	newPayload := encode(bP)

	// 原子条件更新，防止并发重复归还
	res, err := tx.Exec(`UPDATE records SET status='returned',payload=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND kind='borrows' AND status='active' AND deleted_at IS NULL`, newPayload, borrowID)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return errf(409, "already_returned", "borrow record is already returned"), nil
	}

	// good/damaged 恢复全部库存；lost 不恢复丢失数量
	if condition == "good" || condition == "damaged" {
		if be, dbe := recoverStock(tx, equipmentID, quantity); be != nil || dbe != nil {
			return be, dbe
		}
	}
	// damaged/lost 登记赔偿记录（与归还状态/库存更新在同一事务）
	if condition != "good" {
		cres, err := tx.Exec(`INSERT INTO damage_compensations(borrow_id,student_id,student_name,equipment_id,equipment_name,amount,status,processing_note,responsible_confirmer,return_condition,return_date) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			borrowID, studentID, studentName, equipmentID, equipmentName, compAmount, compStatus, compNote, confirmer, condition, actualReturn)
		if err != nil {
			return nil, err
		}
		compID, err := cres.LastInsertId()
		if err != nil {
			return nil, err
		}
		// 创建时初始状态写入审计：from_status 为空，to_status 为初始状态
		auditNote, _ := json.Marshal(map[string]string{"from_status": "", "to_status": compStatus})
		if _, err := tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?, 'compensation_create', 'damage_compensations', ?, ?)`, actor, compID, string(auditNote)); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// recoverStock 在事务内把数量加回指定器材的可用库存。
func recoverStock(tx *sql.Tx, equipmentID int64, quantity int64) (*apiErr, error) {
	var eqPayload string
	if err := tx.QueryRow(`SELECT payload FROM records WHERE kind='equipment' AND id=? AND deleted_at IS NULL`, equipmentID).Scan(&eqPayload); err != nil {
		if err == sql.ErrNoRows {
			return errf(404, "equipment_not_found", "equipment not found"), nil
		}
		return nil, err
	}
	eqP := payloadMap(raw(eqPayload))
	eqP["stock"] = num(eqP["stock"]) + quantity
	if _, err := tx.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND kind='equipment' AND deleted_at IS NULL`, encode(eqP), equipmentID); err != nil {
		return nil, err
	}
	return nil, nil
}

// actAdjust 实现库存调整：按 delta 增减库存，校验调整后库存不得为负。
// delta 必须是整数（可为负），小数或非数值将被拒绝而非截断。
func (a *app) actAdjust(tx *sql.Tx, in map[string]any, actor string, equipmentID int64) (*apiErr, error) {
	p := payloadMap(in["payload"])
	delta, dok := asInt(p["delta"])
	if !dok {
		return errf(400, "validation_failed", "delta must be an integer"), nil
	}

	var eqPayload string
	if err := tx.QueryRow(`SELECT payload FROM records WHERE kind='equipment' AND id=? AND deleted_at IS NULL`, equipmentID).Scan(&eqPayload); err != nil {
		if err == sql.ErrNoRows {
			return errf(404, "equipment_not_found", "equipment not found"), nil
		}
		return nil, err
	}
	eqP := payloadMap(raw(eqPayload))
	newStock := num(eqP["stock"]) + delta
	if newStock < 0 {
		return errf(400, "invalid_stock", "stock must not be negative"), nil
	}
	eqP["stock"] = newStock
	if _, err := tx.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND kind='equipment' AND deleted_at IS NULL`, encode(eqP), equipmentID); err != nil {
		return nil, err
	}
	return nil, nil
}

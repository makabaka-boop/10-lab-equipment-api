package main

import (
	"database/sql"
	"net/http"
)

// stats 返回分类计数及迭代三新增的赔偿统计：待处理赔偿数、赔偿金额合计、损坏率。
// 金额合计口径：未软删除且 status!='waived' 的赔偿记录 amount 之和。
// 损坏率 = (condition 为 damaged/lost 的已归还借用数) ÷ 全部已归还借用数，分母为 0 返回 0。
func (a *app) stats(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(`SELECT kind,status,COUNT(*) FROM records WHERE deleted_at IS NULL GROUP BY kind,status ORDER BY kind`)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	counts := []map[string]any{}
	for rows.Next() {
		var k, s string
		var c int
		if err := rows.Scan(&k, &s, &c); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		counts = append(counts, map[string]any{"kind": k, "status": s, "count": c})
	}
	if err := rows.Err(); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}

	// 待处理赔偿数
	var pendingCompensations int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM damage_compensations WHERE status='pending' AND deleted_at IS NULL`).Scan(&pendingCompensations); err != nil && err != sql.ErrNoRows {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}

	// 赔偿金额合计：未软删除且非 waived
	var compensationAmountTotal float64
	if err := a.db.QueryRow(`SELECT COALESCE(SUM(amount),0) FROM damage_compensations WHERE deleted_at IS NULL AND status!='waived'`).Scan(&compensationAmountTotal); err != nil && err != sql.ErrNoRows {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}

	// 损坏率：损坏/丢失归还数 ÷ 全部已归还数
	var totalReturns, damagedReturns int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM records WHERE kind='borrows' AND status='returned' AND deleted_at IS NULL`).Scan(&totalReturns); err != nil && err != sql.ErrNoRows {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM records WHERE kind='borrows' AND status='returned' AND deleted_at IS NULL AND json_extract(payload,'$.condition') IN ('damaged','lost')`).Scan(&damagedReturns); err != nil && err != sql.ErrNoRows {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	damageRate := float64(0)
	if totalReturns > 0 {
		damageRate = float64(damagedReturns) / float64(totalReturns)
	}

	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"counts":                    counts,
		"pending_compensations":     pendingCompensations,
		"compensation_amount_total": round2(compensationAmountTotal),
		"damage_rate":               round4(damageRate),
	}})
}

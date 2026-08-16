# 实验器材借用与损坏赔偿管理服务

纯后端 API 服务，使用 Go 标准库 `net/http` + SQLite（`modernc.org/sqlite`，无 CGO）实现，固定监听 `8115`。服务维护学生、器材分类、器材、借用单、检查记录与操作日志，统一 JSON 响应，删除一律软归档。本文档聚焦迭代三「损坏赔偿模块」。

## 迭代三新增内容

- 新表 `damage_compensations`：关联 `records(kind='borrows')` 借用单，字段含 `student_id / equipment_id / return_date / amount / status(pending|confirmed|waived|completed) / processing_note / responsible_confirmer / deleted_at / created_at / updated_at`；数据库约束 `amount >= 0`、`status` 枚举；同一借用单最多一条未删除赔偿（`borrow_id` 上的部分唯一索引）。
- 赔偿记录**仅在损坏/丢失归还时由 `return_equipment` 动作创建**，不提供独立创建接口。
- `GET /api/compensations` 分页列表，支持按 `student_id / equipment_id / status / return_date` 等筛选（非法筛选值返回 400，而非忽略）；`GET /api/compensations/{id}`；`PATCH /api/compensations/{id}` 修改金额/状态/处理备注/责任确认人；`DELETE /api/compensations/{id}` 软删除。处理备注按 Unicode 字符计最多 300；`completed` 记录拒绝任何 PATCH，DELETE 软删除同样被拒（409 `compensation_completed`），以保持「已完成赔偿记录不可再次修改」的不可变约束——软删除会使记录从详情/列表/赔偿统计中消失，属修改行为；PATCH 空请求体或无可修改字段时返回 400；列表与详情默认隐藏软删除记录。
- `GET /api/borrows/{id}` 详情扩展，展示通用借用 payload 及关联的未删除赔偿记录。
- 补全既有动作 `borrow_equipment` / `return_equipment` / `adjust_stock`，三者成功响应统一为 `{"code":0,"message":"done"}`，不含 `data` 字段；失败仍为统一响应格式。`mark_damaged` 为迭代三之前就存在的动作（仅记录审计日志并返回 `{"code":0,"message":"done"}`），保留在动作 allowlist 中以兼容旧客户端。
- 所有赔偿状态创建与变化写 `audit_logs`，`note` 中明确 `from_status / to_status`；软删除也审计；状态更新与软删除均并发安全（事务内带 `status!='completed'` 守卫）。`completed` 同时阻止 PATCH 与 DELETE：软删除会使记录从详情/列表/赔偿统计中消失，与「已完成赔偿记录不可再次修改」的不可变约束冲突，故对 `completed` 一并返回 409 `compensation_completed`。
- `GET /api/stats` 在原 `records` 分类计数基础上新增 `pending_compensations / compensation_amount_total / damage_rate`。
- 所有归还 + 赔偿 + 库存更新在**同一个 SQLite 事务**内完成；赔偿字段非法则整个归还回滚。

## 通用响应格式

```json
{"code":0,"message":"done","data":{},"errors":[]}
```

`data` / `errors` 为空时省略。动作成功响应固定为 `{"code":0,"message":"done"}`（无 `data`）。

## 运行

```bash
go test ./...
DB_PATH=./data/equipment.db go run .
docker buildx build --platform linux/arm64,linux/amd64 -t lab-equipment-api:local .
docker run --rm -p 8115:8115 -v lab-equipment-data:/data lab-equipment-api:local
```

## 请求约定

动作接口统一为 `POST /api/actions/<name>`，请求体：

```json
{"actor":"admin","target_id":1,"note":"备注","payload":{...}}
```

`actor` 与 `target_id` 必填。`borrow_equipment` / `adjust_stock` 的 `target_id` 为器材 ID；`return_equipment` 的 `target_id` 为借用记录 ID。明细参数放在 `payload`。

## 示例 curl

> 以下示例假设服务运行在 `http://localhost:8115`。请按返回的 `id` 替换 `<student_id>`、`<equipment_id>`、`<borrow_id>`、`<compensation_id>`。

### 1. 准备数据（学生、器材）

```bash
# 创建学生
curl -s -X POST http://localhost:8115/api/students -H 'Content-Type: application/json' \
  -d '{"name":"张三","actor":"admin","payload":{"student_no":"s1001"}}'
# => {"code":0,"message":"created","data":{"id":1}}

# 创建器材 stock=4
curl -s -X POST http://localhost:8115/api/equipment -H 'Content-Type: application/json' \
  -d '{"name":"数字万用表","actor":"admin","payload":{"stock":4,"category":"电子器材"}}'
# => {"code":0,"message":"created","data":{"id":2}}
```

### 2. 借出

`borrow_equipment` 的 `target_id` 为器材 ID，`payload` 含 `student_id / quantity / expected_return_date`（预计归还日期不早于当天，缺省取当天）。事务内校验启用学生、器材存在、可用库存充足，并扣减 `equipment.payload.stock`、创建 `kind=borrows` 借用单。

```bash
curl -s -X POST http://localhost:8115/api/actions/borrow_equipment -H 'Content-Type: application/json' \
  -d '{"actor":"admin","target_id":<equipment_id>,"payload":{"student_id":<student_id>,"quantity":2,"expected_return_date":"2026-09-01"}}'
# => {"code":0,"message":"done"}   （无 data 字段）

# 列出借用单取 borrow id
curl -s 'http://localhost:8115/api/borrows?size=10'
```

### 3. 损坏 / 丢失归还并登记赔偿

`return_equipment` 的 `target_id` 为借用记录 ID，`payload` 含 `condition(good|damaged|lost)` 与 `actual_return_date`。库存与赔偿规则：

- `good`：恢复全部库存，不创建赔偿；
- `damaged`：恢复全部库存，创建赔偿；
- `lost`：不恢复丢失数量，创建赔偿。

`damaged/lost` 时可在 `payload.compensation` 中同请求登记 `amount / status / processing_note / responsible_confirmer`（均可缺省，默认 `amount=0`、`status=pending`）；任一字段非法（金额为负、金额为非数值字符串/null/对象、状态非枚举、备注超 300 字符）则**整个归还回滚**，库存与借用单状态不变。赔偿字段也可平铺在 `payload` 中。整数类字段（`target_id / student_id / quantity / delta`）必须为整数，小数或非数值将被拒绝而非截断；`expected_return_date / actual_return_date` 必须为严格的 `YYYY-MM-DD` 真实日期，且实际归还日期不早于借出日期。

```bash
# 损坏归还：恢复全部库存 + 登记赔偿 amount=300
curl -s -X POST http://localhost:8115/api/actions/return_equipment -H 'Content-Type: application/json' \
  -d '{"actor":"admin","target_id":<borrow_id>,"payload":{"condition":"damaged","actual_return_date":"2026-08-20","compensation":{"amount":300,"status":"pending","processing_note":"屏幕破裂","responsible_confirmer":"teacher01"}}}'
# => {"code":0,"message":"done"}

# 丢失归还：不恢复库存 + 登记赔偿
curl -s -X POST http://localhost:8115/api/actions/return_equipment -H 'Content-Type: application/json' \
  -d '{"actor":"admin","target_id":<borrow_id>,"payload":{"condition":"lost","compensation":{"amount":500,"status":"pending","processing_note":"整机遗失"}}}'
# => {"code":0,"message":"done"}

# 库存调整：防负数
curl -s -X POST http://localhost:8115/api/actions/adjust_stock -H 'Content-Type: application/json' \
  -d '{"actor":"admin","target_id":<equipment_id>,"payload":{"delta":2}}'
# => {"code":0,"message":"done"}
```

### 4. 修改赔偿状态 / 字段

`PATCH /api/compensations/{id}` 可修改 `amount / status / processing_note / responsible_confirmer`。`completed` 记录拒绝任何 PATCH；空请求体或无可修改字段返回 400。状态变化写入审计，`note` 记录 `from_status / to_status`。`DELETE` 软删除同样受 `completed` 不可变约束限制：对 `completed` 记录执行 DELETE 返回 409 `compensation_completed`（软删除会使记录从详情/列表/赔偿统计中消失，属修改行为）；非 `completed` 记录仍可软删除。

```bash
# 确认
curl -s -X PATCH http://localhost:8115/api/compensations/<compensation_id> -H 'Content-Type: application/json' \
  -d '{"actor":"admin","status":"confirmed","processing_note":"已核实"}'
# => {"code":0,"message":"updated"}

# 完结
curl -s -X PATCH http://localhost:8115/api/compensations/<compensation_id> -H 'Content-Type: application/json' \
  -d '{"actor":"admin","status":"completed"}'
# => {"code":0,"message":"updated"}

# 完结后 DELETE 被拒（不可变）
curl -s -X DELETE 'http://localhost:8115/api/compensations/<compensation_id>?actor=admin'
# => {"code":409,"message":"compensation_completed","errors":["completed compensation cannot be modified"]}

# 非 completed 记录可软删除
curl -s -X DELETE 'http://localhost:8115/api/compensations/<compensation_id>?actor=admin'
# => {"code":0,"message":"deleted"}
```

### 5. 筛选赔偿列表

```bash
# 按状态筛选
curl -s 'http://localhost:8115/api/compensations?status=pending&page=1&size=10'

# 按学生 + 器材 + 归还日期区间筛选
curl -s 'http://localhost:8115/api/compensations?student_id=1&equipment_id=2&return_date_from=2026-08-01&return_date_to=2026-08-31'

# 精确匹配归还日期
curl -s 'http://localhost:8115/api/compensations?return_date=2026-08-20'

# 单条详情
curl -s http://localhost:8115/api/compensations/<compensation_id>
```

### 6. 借用详情（含关联赔偿）

```bash
curl -s http://localhost:8115/api/borrows/<borrow_id>
# data.payload 为通用借用 payload（student_id/quantity/expected_return_date/actual_return_date/condition/...），
# data.compensations 为该借用单关联的未软删除赔偿记录数组。
```

### 7. 统计

```bash
curl -s http://localhost:8115/api/stats
```

```json
{
  "code": 0,
  "message": "ok",
  "data": {
    "counts": [{"kind":"students","status":"active","count":1}, ...],
    "pending_compensations": 1,
    "compensation_amount_total": 800.0,
    "damage_rate": 1.0
  }
}
```

**统计口径：**

- `counts`：`records` 表中未软删除记录按 `kind / status` 的分组计数（原 records 统计，保留）。
- `pending_compensations`：未软删除且 `status='pending'` 的赔偿记录数。
- `compensation_amount_total`：未软删除且 `status != 'waived'`（已减免的不计入）的赔偿记录 `amount` 之和，四舍五入到 2 位小数。
- `damage_rate`：`(condition 为 damaged 或 lost 的已归还借用数) ÷ 全部已归还借用数`，四舍五入到 4 位小数；分母为 0 时返回 0。
  - 「已归还」指 `records` 中 `kind='borrows' AND status='returned' AND deleted_at IS NULL`；
  - 「损坏/丢失归还」指上述已归还记录中 `payload.condition` 为 `damaged` 或 `lost`。

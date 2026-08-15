# 实验器材借用管理服务

纯后端 API 服务，使用 Go 编写并固定监听 `8115`，数据写入 SQLite。服务面向实验室管理员、课程助教和自助借还设备，维护学生、器材分类、器材、借用单、检查记录和操作日志，统一 JSON 响应，删除采用软归档。

题目要点：实现一套标准 RESTful 后端服务，聚焦实验器材从登记、借出、归还到损坏记录的后台流转。创建器材需校验名称非空、库存为非负数、分类有效；借出时校验学生启用、预计归还日期不早于当天、可用库存充足，同一学生最多保留 5 条未归还记录。归还时记录实际日期、完好状态，损坏或丢失必须填写备注，逾期天数自动计算。借出、归还和库存调整写入审计日志，并建议在事务中完成，避免库存为负或重复归还。统计接口返回今日待还、逾期清单、热门器材排行和分类库存。项目难度中等，总代码量控制在 3000 行以内。

## 迭代二｜借用审批与用途登记模块

在原有通用 CRUD 与统一响应基础上，扩展器材借用流程，引入**审批工作流**与**用途登记**：

- 学生提交借用申请默认 `pending`（待审批）；申请需登记**借用用途、课程名称、指导老师、预计归还日期、申请数量**。
- 管理员审批通过后，在**同一事务**内校验并扣减可用库存、生成可按原有逻辑归还的借用单；审批拒绝必须填写拒绝原因，不扣库存、不生成借用单。
- 已通过的借用单按原有归还逻辑处理：归还时恢复库存，并防止重复归还。
- 创建申请校验：学生存在且启用；用途非空；预计归还日期不早于服务器当天；申请数量为正且不超过可用库存；同一学生对同一器材只能存在一条待审批申请。
- 借用列表支持按学生、器材、审批状态、预计归还日期筛选；详情接口展示完整审批信息与归还信息。
- `/api/stats` 在保留原统计内容的基础上，新增待审批数量与各分类借用申请数。

### 数据模型

沿用原 `records` 通用资源表，新增三张领域表承载审批与库存语义，并通过 SQLite 事务与约束保证一致性：

- `borrow_applications`：借用申请单。字段含 `student_id`、`equipment_id`、`quantity`、`purpose`、`course_name`、`instructor`、`expected_return_date`、`approval_status`(pending/approved/rejected)、`approval_note`、`approver`、`approved_at`、`borrow_id`。`CHECK(quantity>0)`、`CHECK(approval_status IN (...))`。
- `borrow_applications` 上建立**部分唯一索引** `uniq_pending_app(student_id, equipment_id) WHERE approval_status='pending'`，在并发下保证“同一学生同一器材仅一条待审批申请”。
- `borrow_records`：审批通过后生成的借用单。`application_id` 带 `UNIQUE` 约束，从数据库层面防止同一申请重复审核；`status`(borrowed/returned)。
- `equipment_stock`：器材库存。`CHECK(total>=0)`、`CHECK(available>=0)`、`CHECK(available<=total)`，保证库存不能为负；`available = total - 在借数量`，随审批扣减、随归还恢复。

并发保证：
1. **库存不能为负**：审批时 `UPDATE equipment_stock SET available=available-? WHERE equipment_id=? AND available>=?`，`available>=?` 条件配合 `CHECK(available>=0)` 使并发下超额审批必然失败。
2. **同一申请不能重复审核**：`borrow_records.application_id` 唯一约束 + 申请状态条件更新（`WHERE approval_status='pending'`）双重保证。
3. **唯一待审批规则**：部分唯一索引在并发下使第二条待审批申请直接违反约束回滚。

### 接口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/api/actions/borrow_equipment` | 学生提交借用申请（默认 pending） |
| POST | `/api/actions/approve_borrow` | 管理员审批通过（同事务校验并扣减库存、生成借用单） |
| POST | `/api/actions/reject_borrow` | 管理员审批拒绝（必须填写拒绝原因，不扣库存） |
| POST | `/api/actions/return_equipment` | 归还已通过借用单（恢复库存，防止重复归还） |
| GET | `/api/borrows` | 借用申请列表，支持筛选 |
| GET | `/api/borrows/:id` | 借用申请详情（含审批与归还信息） |
| GET | `/api/stats` | 统计（含待审批数量、各分类借用申请数） |
| GET/POST/PATCH/DELETE | `/api/{students,categories,equipment,inspection_logs}` | 原有通用 CRUD（保持不变） |

> `borrows` 资源改为领域专用，仅提供 GET 列表与详情；提交借用统一通过 `POST /api/actions/borrow_equipment`。`borrow_equipment`/`return_equipment` 成功响应保持原 `code:0, message:"done"` 兼容，并在 `data` 中返回业务结果。

所有成功响应统一为 `{code, message, data}`，失败响应为 `{code, message, errors}`。

## 运行

```bash
go test ./...
DB_PATH=./data/equipment.db go run .
docker buildx build --platform linux/arm64,linux/amd64 -t lab-equipment-api:local .
docker run --rm -p 8115:8115 -v lab-equipment-data:/data lab-equipment-api:local
```

## 示例

### 准备：创建学生与器材

```bash
curl -X POST http://localhost:8115/api/students -H 'Content-Type: application/json' \
  -d '{"name":"张三","actor":"admin","payload":{"no":"s1001"}}'
# => {"code":0,"message":"created","data":{"id":1}}

curl -X POST http://localhost:8115/api/equipment -H 'Content-Type: application/json' \
  -d '{"name":"数字万用表","actor":"admin","payload":{"stock":8,"category":"电子器材"}}'
# => {"code":0,"message":"created","data":{"id":2}}
```

### 提交借用申请（默认待审批）

```bash
curl -X POST http://localhost:8115/api/actions/borrow_equipment -H 'Content-Type: application/json' \
  -d '{"actor":"s1","student_id":1,"equipment_id":2,"quantity":3,"purpose":"课程实验","course_name":"电子线路实验","instructor":"李老师","expected_return_date":"2099-12-31"}'
# => {"code":0,"message":"done","data":{"application_id":1,"approval_status":"pending"}}
```

### 审批通过（同事务校验并扣减库存、生成借用单）

```bash
curl -X POST http://localhost:8115/api/actions/approve_borrow -H 'Content-Type: application/json' \
  -d '{"approver":"admin","application_id":1,"note":"同意借用"}'
# => {"code":0,"message":"done","data":{"application_id":1,"approval_status":"approved","borrow_id":1}}
```

### 审批拒绝（必须填写拒绝原因，不扣库存）

```bash
curl -X POST http://localhost:8115/api/actions/reject_borrow -H 'Content-Type: application/json' \
  -d '{"approver":"admin","application_id":1,"note":"用途与课程不符"}'
# => {"code":0,"message":"done","data":{"application_id":1,"approval_status":"rejected"}}
```

### 归还（恢复库存，防止重复归还）

```bash
curl -X POST http://localhost:8115/api/actions/return_equipment -H 'Content-Type: application/json' \
  -d '{"actor":"s1","borrow_id":1,"note":"完好归还"}'
# => {"code":0,"message":"done","data":{"borrow_id":1,"status":"returned"}}
```

### 列表筛选（按学生、器材、审批状态、预计归还日期）

```bash
# 全部
curl 'http://localhost:8115/api/borrows?page=1&size=10'
# 按学生
curl 'http://localhost:8115/api/borrows?student_id=1'
# 按器材
curl 'http://localhost:8115/api/borrows?equipment_id=2'
# 按审批状态
curl 'http://localhost:8115/api/borrows?approval_status=pending'
# 按预计归还日期
curl 'http://localhost:8115/api/borrows?expected_return_date=2099-12-31'
# 组合筛选
curl 'http://localhost:8115/api/borrows?student_id=1&approval_status=approved'
```

### 详情（完整审批信息与归还信息）

```bash
curl http://localhost:8115/api/borrows/1
# => {
#   "code":0,"message":"ok",
#   "data":{
#     "id":1,"student_id":1,"student_name":"张三","equipment_id":2,"equipment_name":"数字万用表",
#     "quantity":3,"purpose":"课程实验","course_name":"电子线路实验","instructor":"李老师",
#     "expected_return_date":"2099-12-31","approval_status":"approved","approval_note":"同意借用",
#     "approver":"admin","approved_at":"...","borrow_id":1,
#     "borrow":{"id":1,"status":"returned","borrowed_at":"...","returned_at":"...","return_note":"完好归还"}
#   }
# }
```

### 统计（保留原内容，新增待审批数量与各分类借用申请数）

```bash
curl http://localhost:8115/api/stats
# => {
#   "code":0,"message":"ok",
#   "data":{
#     "records":[{"kind":"students","status":"active","count":1}, ...],
#     "pending_applications":2,
#     "applications_by_category":[{"category":"电子器材","count":2},{"category":"测量工具","count":1}]
#   }
# }
```

### 其它原有接口

```bash
curl http://localhost:8115/health
curl 'http://localhost:8115/api/equipment?page=1&size=10&q=万用表&sort=name'
```

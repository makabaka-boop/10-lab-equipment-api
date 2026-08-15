# 实验器材借用管理服务

纯后端 API 服务，使用 Go 编写并固定监听 `8115`，数据写入 SQLite。服务面向实验室管理员、课程助教和自助借还设备，维护学生、器材分类、器材、借用单、检查记录、操作日志和器材保养计划，统一 JSON 响应，删除采用软归档。

题目要点：实现一套标准 RESTful 后端服务，聚焦实验器材从登记、借出、归还到损坏记录的后台流转。创建器材需校验名称非空、库存为非负数、分类有效；借出时校验学生启用、预计归还日期不早于当天、可用库存充足，同一学生最多保留 5 条未归还记录。归还时记录实际日期、完好状态，损坏或丢失必须填写备注，逾期天数自动计算。借出、归还和库存调整写入审计日志，并建议在事务中完成，避免库存为负或重复归还。统计接口返回今日待还、逾期清单、热门器材排行和分类库存。项目难度中等，总代码量控制在 3000 行以内。

## 器材保养计划模块

在现有器材、分类和检查记录基础上新增器材保养计划模块，支持为器材设置保养周期（天）、上次保养日期、下次保养日期、负责人和备注。

- `POST /api/maintenance_plans` 创建保养计划。校验：器材存在且未软删除；`cycle_days > 0`；下次保养日期不得早于上次保养日期；同一器材仅允许一条启用计划（409 冲突）。
- `GET /api/maintenance_plans` 计划默认列表，展示所有未软删除器材对应的计划（支持 `enabled`、`equipment_id`、`responsible_person`、`category`、`status`、`q` 筛选及分页）。
- `GET /api/maintenance_plans/pending` 待保养清单，返回 `next_maintenance_date <= date`（默认今天）的启用计划，支持按 `category`、`responsible_person`、`status`、`date` 筛选。
- `GET/PATCH/DELETE /api/maintenance_plans/{id}` 计划详情、更新（可启用/停用）、删除。
- `POST /api/maintenance_plans/{id}/complete` 完成保养。在同一事务中写入检查记录（`inspection_logs`），并将计划的上次保养日期更新为完成日期、下次保养日期按周期计算（完成日期 + `cycle_days`）。
- 器材软删除后计划数据保留，但默认列表、待保养清单、详情及统计中均不再展示该器材的计划。
- `GET /api/stats` 在原有按 `kind/status` 汇总的基础上，新增 `maintenance.today_pending`（今日待保养数）、`maintenance.overdue`（逾期保养数）和 `maintenance.by_category`（按分类汇总的保养任务数），保持统一响应结构。

## 运行

```bash
go test ./...
DB_PATH=./data/equipment.db go run .
docker buildx build --platform linux/arm64,linux/amd64 -t lab-equipment-api:local .
docker run --rm -p 8115:8115 -v lab-equipment-data:/data lab-equipment-api:local
```

## 示例

```bash
curl http://localhost:8115/health
curl -X POST http://localhost:8115/api/equipment -H 'Content-Type: application/json' -d '{"name":"数字万用表","actor":"admin","payload":{"stock":8,"category":"电子器材"}}'
curl 'http://localhost:8115/api/equipment?page=1&size=10&q=万用表&sort=name'
curl -X POST http://localhost:8115/api/actions/borrow_equipment -H 'Content-Type: application/json' -d '{"actor":"s1001","target_id":1,"note":"课程实验借用"}'
curl http://localhost:8115/api/stats
```

### 保养计划

```bash
# 创建保养计划（器材 id=1，周期 30 天）
curl -X POST http://localhost:8115/api/maintenance_plans -H 'Content-Type: application/json' -d '{
  "equipment_id": 1,
  "cycle_days": 30,
  "last_maintenance_date": "2026-07-15",
  "next_maintenance_date": "2026-08-15",
  "responsible_person": "张三",
  "notes": "例行保养",
  "actor": "admin"
}'

# 查询待保养清单（按分类、负责人、状态、日期筛选）
curl 'http://localhost:8115/api/maintenance_plans/pending?category=电子器材&responsible_person=张三&status=active&date=2026-08-15'

# 完成保养（在同事务写入检查记录并按周期更新下次保养日期）
curl -X POST http://localhost:8115/api/maintenance_plans/1/complete -H 'Content-Type: application/json' -d '{
  "actor": "admin",
  "note": "已完成清洁与校准",
  "date": "2026-08-15"
}'

# 计划默认列表与详情
curl 'http://localhost:8115/api/maintenance_plans?page=1&size=10'
curl http://localhost:8115/api/maintenance_plans/1
```

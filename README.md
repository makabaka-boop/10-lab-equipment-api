# 实验器材借用管理服务

纯后端 API 服务，使用 Go 编写并固定监听 `8115`，数据写入 SQLite。服务面向实验室管理员、课程助教和自助借还设备，维护学生、器材分类、器材、借用单、检查记录和操作日志，统一 JSON 响应，删除采用软归档。

题目要点：实现一套标准 RESTful 后端服务，聚焦实验器材从登记、借出、归还到损坏记录的后台流转。创建器材需校验名称非空、库存为非负数、分类有效；借出时校验学生启用、预计归还日期不早于当天、可用库存充足，同一学生最多保留 5 条未归还记录。归还时记录实际日期、完好状态，损坏或丢失必须填写备注，逾期天数自动计算。借出、归还和库存调整写入审计日志，并建议在事务中完成，避免库存为负或重复归还。统计接口返回今日待还、逾期清单、热门器材排行和分类库存。项目难度中等，总代码量控制在 3000 行以内。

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

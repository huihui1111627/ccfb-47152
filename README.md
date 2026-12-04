# ShipDB —— 一个 Go 写的小型关系数据库事务内核 + 多会话控制台

场景：船舶登记处每年年初批量办理船籍续期，一个批次几百条船。旧程序每办一条船设一个保存点，
一个批次几千个保存点，越往后越慢，中间一条证书过期就要整批撤销重来。

本仓库用 **纯 Go 标准库** 实现了一个小型关系数据库的事务部分，并配一个零依赖的中文网页控制台：

- 建表 / 建索引（单列、复合、唯一）/ 增删改查 / `ORDER BY` / `LIMIT OFFSET` / `LIKE` / `IN`
- 事务 `BEGIN / COMMIT / ROLLBACK`
- 保存点 `SAVEPOINT / ROLLBACK TO SAVEPOINT / RELEASE SAVEPOINT`，**设/释放/回退栈操作 O(1)**，不随已有保存点数量变慢
- 可双向滚动、绝对/相对跳转的游标（`DECLARE / OPEN / FETCH / MOVE / CLOSE`），支持
  `SCROLL`、`WITH HOLD`（提交后保留、回滚关闭）、`FOR UPDATE`（读到哪行锁哪行）、
  `UPDATE/DELETE ... WHERE CURRENT OF 游标`
- 同进程多会话并发：版本化行存储（read-committed + 自己的写可见）、行级排他锁、
  FIFO 等待队列、等待图死锁检测、锁等待超时
- HTTP API + 内嵌网页：开多个会话窗口输语句，看每个会话的保存点层次、持有锁、
  游标位置/当前行、谁在等谁的实时等待图、保存点耗时随 N 变化的图表、一键锁等待演示
- 自测：固定种子船籍数据随机脚本，与“每个保存点整份复制数据库状态”的笨办法参照引擎
  **逐条语句对拍**；12 会话随机并发压测；专用锁等待/死锁场景；`-race` 全绿

## 快速开始

```bash
# 启动网页控制台（默认 :8080，内置固定种子 20261205 的 300 条船）
go run ./cmd/shipdb
# 打开 http://localhost:8080/

# 自定义
go run ./cmd/shipdb -addr :18080 -seed 42 -ships 1000 -lock-timeout 10s
```

```bash
make test     # 全部自测（含随机对拍、锁场景、并发压测）
make race     # 竞态检测
make vet      # go vet
make fmt      # gofmt
```

## 目录结构

```
cmd/shipdb/main.go            启动入口（HTTP 服务 + 种子数据）
internal/engine/
  lexer.go parser.go ast.go   SQL 词法 / 递归下降解析 / AST
  value.go expr.go like.go    动态值、类型 coercion、表达式求值
  catalog.go                  Table/Column/Index（有序索引、版本链 RowChain）
  lock.go                      行锁管理器、FIFO 队列、等待图、死锁检测
  tx.go                        Tx、保存点栈、撤销日志、锁水位回退
  engine.go                    Engine/Session、语句分发、DDL/DML、状态快照
  query.go                     查询执行、排序/分页、索引候选选择
  nav.go                       游标导航纯函数与边界状态（精确定义）
  cursor.go                    游标 OPEN/FETCH/MOVE/CLOSE/CURRENT OF
  seed.go scriptgen.go         固定种子船籍数据 + 随机语句生成器
  reference.go                 笨办法参照引擎（每保存点整库深拷贝）
  bench.go                     保存点规模基准（真实引擎 vs 笨办法 vs 模拟旧实现）
  *_test.go                    语义测试 / 随机对拍 / 锁场景 / 并发压测
internal/server/
  server.go embed.go          HTTP API
  web/index.html               单文件中文控制台（原生 JS + SVG，无外部依赖）
  server_test.go               HTTP 端到端测试（含经 HTTP 的锁等待流程）
docs/SEMANTICS.md              游标 / 保存点 / 锁的完整规则（务必先读）
```

## 支持的 SQL 子集

```sql
CREATE TABLE [IF NOT EXISTS] t (
  col INTEGER|INT|BIGINT|REAL|DOUBLE|FLOAT|TEXT|VARCHAR(n)|CHAR(n)|DATE|BOOLEAN,
  [PRIMARY KEY] [NOT NULL] [UNIQUE] [DEFAULT literal], ...
);
CREATE [UNIQUE] INDEX [IF NOT EXISTS] idx ON t (col [ASC|DESC], ...);
DROP TABLE [IF EXISTS] t;  DROP INDEX [IF EXISTS] idx [ON t];
SHOW TABLES;

INSERT INTO t [(col,...)] VALUES (expr,...)[,(...)];
UPDATE t SET col=expr [,...] [WHERE pred | WHERE CURRENT OF c];
DELETE FROM t [WHERE pred | WHERE CURRENT OF c];
SELECT [DISTINCT] expr|* FROM t [WHERE pred]
       [ORDER BY col [ASC|DESC] [,...]] [LIMIT n [OFFSET m]] [FOR UPDATE];

BEGIN [TRANSACTION|WORK];  COMMIT [WORK];  ROLLBACK [WORK];
SAVEPOINT name;  ROLLBACK [TO [SAVEPOINT]] name;  RELEASE [SAVEPOINT] name;

DECLARE c [SCROLL|NO SCROLL] CURSOR [WITH HOLD|WITHOUT HOLD] FOR <select> [FOR UPDATE];
OPEN c;  CLOSE c;
FETCH [NEXT|PRIOR|FIRST|LAST|ABSOLUTE n|RELATIVE n] [FROM|IN] c;   -- 也支持 FETCH n FROM c
MOVE  [NEXT|PRIOR|FIRST|LAST|ABSOLUTE n|RELATIVE n] [FROM|IN] c;
```

谓词：`= != <> < <= > >=`、`AND/OR/NOT`、`IS [NOT] NULL`、`[NOT] LIKE`（`% _`）、
`[NOT] IN (...)`、括号、数值算术 `+ - * /`。标识符大小写不敏感，字符串单引号、`''` 转义。
`INTEGER PRIMARY KEY` 是内部 rowid 别名（插入时给值即用该值为 rowid；不允许 UPDATE 修改它）。

## HTTP API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/` | 网页控制台（内嵌） |
| GET | `/api/health` | 健康检查 |
| POST | `/api/sessions` | 新建会话，返回会话状态 |
| GET | `/api/sessions` | 全部会话状态（含保存点/锁/游标） |
| GET | `/api/sessions/{id}` | 单个会话状态 |
| DELETE | `/api/sessions/{id}` | 关闭会话（回滚未提交事务） |
| POST | `/api/sessions/{id}/exec` | 执行 `{"sql":"..."}`，返回 `Result` |
| GET | `/api/graph` | 全部会话状态 + 锁等待边 `waiter→holder` |
| GET | `/api/catalog` | 表、列约束、索引与键数、行数 |
| GET | `/api/bench/savepoints?counts=200,500,...` | 保存点耗时序列 |
| POST | `/api/admin/reseed` | 用固定种子重建演示引擎 |

`Result` 关键字段：`ok, code, error, message, columns[{name,type}], rows[[...]],
affected, cursor{name,state,position,row_number,total,status,row_id,columns,current_row,query},
index_used, elapsed_ns`。错误码见 `internal/engine/errors.go`
（`PARSE_ERROR / UNKNOWN_TABLE / UNIQUE_VIOLATION / PRIMARY_KEY_VIOLATION /
CURSOR_ROW_DELETED / CURSOR_ROW_NO_LONGER_MATCHES / SAVEPOINT_NOT_FOUND /
LOCK_TIMEOUT / DEADLOCK ...`）。

## 自测与对拍

```bash
go test ./... -count=1          # 全部
go test -race ./... -count=1    # 竞态
go test ./internal/engine -run TestDifferentialRandom -v
```

- `TestDifferentialRandom*`：固定种子生成船籍表（约 80–300 条）与 260–500 步随机脚本，
  每条语句在**真实引擎**与 **`DumbEngine`（每个 SAVEPOINT 深拷贝整库）** 上各跑一遍，
  逐语句比对 `ok/错误码/列/行/影响行数/游标位置与当前行`，最后比对全表 dump。
  11 个种子 + 300 船大批量 + 1500 保存点重压全部一致。
- `TestLockWaitSavepointRelease` / `TestHTTPLockWaitRelease`：双会话构造
  “保存点前锁 row1、保存点后经 FOR UPDATE 游标锁 row2”，断言等待图边、
  `ROLLBACK TO` 后 row2 等待者继续、row1 等待者仍阻塞、A 提交后才放行，最终值正确。
- `TestDeadlockDetection`：A 持 1 等 2、B 持 2 等 1，新加入的 B 立即收到 `DEADLOCK`，
  回滚后 A 继续，无挂起。
- `TestConcurrentRandomSessions`：12 个会话 × 140 步固定种子随机脚本并发
  （保存点/退回/释放/提交/回滚/游标边读边改/FOR UPDATE），只允许预期的锁/约束/游标错误码，
  结束后等待图为空；`TestConcurrentSavepointStorm`：6 会话各 3000 保存点 + 并发回退。
- `TestSavepointTenThousand` / `TestBenchmarkReportRuns`：12000 保存点建立约 5.7ms
  （约 **476 ns/个**），回退首帧约 16µs；基准中真实 SAVEPOINT 单耗在 100→4000 个保存点间
  比值约 1.04（不随 N 增长），而笨办法整库拷贝约 43–63 µs/个（随数据量/拷贝成本上升，
  且每次保存点都全量复制）。

## 网页控制台怎么用

1. 打开页面会自动建一个会话并跑一条示例查询；点「＋ 新建会话窗口」可开多个窗口。
2. 每个卡片里直接输入 SQL（Ctrl/⌘+Enter 执行）；卡片实时显示：
   - **保存点层次**：按栈顺序的 chip（深度、名称，悬停看 undo/锁水位）；
   - **持有锁**：资源 `表:rowid`、模式 X、重入计数、以及“在哪个保存点之后取得”；
   - **游标**：查询文本、`第 x/n 行 · 状态`、当前行内容、首行/上一行/下一行/末行、
     跳第 N 行（ABSOLUTE）、相对 ±n（RELATIVE）、CLOSE、删除当前行、续期当前船；
3. 右侧**锁等待图**每秒刷新：节点是会话（橙=语句执行中，可能在等锁；蓝=事务中），
   红边 `等待者 → 持有者` 并标注资源；下方还有文字版等待列表。
4. 「🔗 锁等待演示」自动搭建双会话场景并把 B 的阻塞 UPDATE 挂起，
   然后由你点击让 A `ROLLBACK TO SAVEPOINT sp`，直观看到“只放保存点之后的锁、等待者继续”。
5. 「📈 保存点操作耗时」运行基准并画对数轴折线图：真实引擎三条平线 vs 笨办法拷贝/旧扫描曲线。

完整语义规则（游标位置约定、边界状态、CURRENT OF 错误、保存点与锁的生命周期、
WITH HOLD、隔离与可见性）见 **[docs/SEMANTICS.md](docs/SEMANTICS.md)**。

## 设计要点

- **保存点 O(1)**：事务维护 `undo []*UndoEntry` 与保存点栈，帧只记录两个长度水位
  （undo 日志长度、锁获取日志长度）。`SAVEPOINT` 仅 append 一帧；`RELEASE` 仅 reslice；
  `ROLLBACK TO` 按水位逆序撤销（成本正比于被撤销的修改量，与历史保存点总数无关），
  并把帧栈 reslice 到目标帧（目标帧保留，PG 风格可重复回退）。
- **锁水位**：每次成功加锁在 `Tx.lockAcqs` 记一条；回退到保存点时逐条弹出并
  同步递减锁管理器重入计数，某 key 计数归零才真正释放并 FIFO 唤醒下一个等待者。
- **MVCC 版本链**：每行一条 `RowChain`，写操作追加不可变 `RowVersion` 并移动链头；
  读按 read-committed 选“本事务版本或已提交版本”。撤销=把链头/索引交换回旧版本。
  索引在表锁内维护并随撤销反向交换；当表存在未最终化的行写时查询退化为全扫描，
  保证索引候选路径不违反可见性（无并发写时索引用于等值/范围候选）。
- **游标是活的**：OPEN 时固化有序 rowid 序列，FETCH 时按当前事务视图实时解析目标行；
  目标行被删 → `row_gone`；`WHERE CURRENT OF` 重新校验存在性与游标谓词，失败给明确错误码。

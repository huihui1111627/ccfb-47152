# ShipDB 语义规则说明书

本文档固定本实现（以及自测参照引擎）对外可观察的行为。网页、API、测试与对拍都以这里为准。

## 1. 会话与事务

- 每个 HTTP 会话窗口对应一个 `Session`；同一会话的语句串行执行（会话互斥锁），
  不同会话在同一进程内真正并发。
- 没有显式 `BEGIN` 时，每条 DML/查询/DDL 是一个**自动提交事务**：语句成功即提交，
  语句失败则把该语句自身的部分修改全部撤销（语句级原子性）。
- `BEGIN` 开启会话事务；已在事务中再 `BEGIN` 是成功的空操作（返回提示，不报错）。
- 以下语句在自动提交模式下会**隐式开启一个持久事务**（因为它们需要事务作用域）：
  `SAVEPOINT`、`RELEASE`、`ROLLBACK TO`、`DECLARE CURSOR`。之后必须 `COMMIT`/`ROLLBACK` 结束。
- `COMMIT`：所有修改对其他会话可见；释放本事务全部行锁；关闭所有非 `WITH HOLD` 游标；
  `WITH HOLD` 游标保留到会话。
- `ROLLBACK`（不带 `TO`）：撤销本事务全部修改；释放全部行锁；**关闭所有游标，
  包括 `WITH HOLD` 游标**（事务被放弃时保留游标随之关闭，需求 6）。
- `COMMIT`/`ROLLBACK` 在自动提交模式下是空操作成功。

隔离级别：**Read Committed + 自己的写总是可见**。每行有版本链，读选择
“本事务创建的最新版本”或“最近的已提交版本”。写冲突用行锁串行化，不做快照隔离。

## 2. 保存点层次与三种操作（需求 3、5）

保存点在事务内形成 LIFO 栈，帧记录：

- `name`；`depth`（建立时栈深，从 1 开始）；
- `undo_len`：建立时撤销日志长度（修改水位）；
- `lock_len`：建立时锁获取记录长度（锁水位）。

名称允许重复，解析为**栈顶同名帧**；随机测试一律用唯一名。

### SAVEPOINT name

仅追加一帧，**O(1)**，不复制数据、不扫描已有帧。几万个保存点的建立耗时不随 N 增长
（实测 12000 个约 5.7ms，约 476ns/个，含 SQL 解析与 HTTP 外的 ExecSQL 开销）。

### ROLLBACK TO SAVEPOINT name

1. 按逆序撤销撤销日志中 `[undo_len, end)` 的全部条目（修改、索引、DDL），
   代价与**被撤销的修改量**成正比，与历史保存点总数无关；
2. 按锁水位弹出 `[lock_len, end)` 的锁获取记录，逐条释放对应行锁（见第 4 节）；
3. 删除目标帧**之上**的所有帧（slice 重切，O(1) 帧处理）；**目标帧本身保留**
   （PostgreSQL 风格，可对同一保存点反复 `ROLLBACK TO`）；
4. 名称查找走 `name → 栈下标` 映射（O(1)，映射在栈截断后带校验，失效时回退反向扫描，
   并正确兼容重名）；找不到名称 → 错误码 `SAVEPOINT_NOT_FOUND`，且不产生任何副作用。

实测 16000 个空保存点下 `ROLLBACK TO` 最底部首帧约 2–3µs（含 SQL 解析与结果构造），
200 个时约 0.6µs，不随 N 线性恶化。

回退到保存点后，游标不关闭；其 rowid 序列不变，但目标行可能已被撤销/恢复，
读取时按当前状态解析（见第 3 节 `row_gone`）。

### RELEASE SAVEPOINT name

- 删除该帧及其之上的所有帧（仅丢弃标记，**不撤销任何修改、不释放任何锁**）。
- 被释放帧区间内的修改仍在事务撤销日志中，**归并到上一层保存点的水位覆盖范围**：
  之后 `ROLLBACK TO` 父保存点时，这些修改会和父层之后的修改一起被撤销（需求 3）。
- `COMMIT` 时所有修改生效，释放保存点不影响提交内容。
- 找不到名称 → `SAVEPOINT_NOT_FOUND`。

### 性能保证与对照

网页「保存点操作耗时」面板用独立引擎测量 N = 200…16000：
真实引擎的 `SAVEPOINT` 均耗、`RELEASE` 均耗为近似水平线（~0.4–0.6µs/op）；
`ROLLBACK TO` 第一个空保存点为单次 O(1) 栈 reslice（~1–16µs，含解析）。
对照曲线：

- **笨办法参照**（`DumbEngine`）：每个 `SAVEPOINT` 都把整库（表结构+行+索引）深拷贝一份，
  单耗约 43–63µs/次（200 行数据），N 越大总耗时线性累积；
- **模拟旧实现**：每次设保存点都遍历整个已有栈做检查/记账，单耗随 N 线性上升。

## 3. 游标与滚动规则（需求 1、4、6、7）

### 生命周期

`DECLARE c [SCROLL] CURSOR [WITH HOLD|WITHOUT HOLD] FOR <select>` 只登记定义
（并校验表/列）；`OPEN c` 执行查询，按查询的 `ORDER BY/LIMIT/OFFSET` 得到**有序 rowid
序列** `RowIDs[0..n-1]`，游标位置初始为 `-1`（第一行之前）。本实现所有游标都可双向滚动
（`SCROLL/NO SCROLL` 被接受但不限制能力）。`CLOSE c` 销毁游标。

- 非 HOLD 游标在 `COMMIT` 时关闭；`ROLLBACK` 时（含整体回滚）所有游标关闭。
- `WITH HOLD` 游标在 `COMMIT` 后保留，可继续 `FETCH`（此后每条读取按自动提交的
  最新已提交视图解析）；`ROLLBACK` 会关闭 HOLD 游标（需求 6）。
- `WITH HOLD` 与 `FOR UPDATE` 不能同时声明 → `HOLD_FOR_UPDATE_NOT_SUPPORTED`
  （提交后事务锁已释放，保留游标无法继续持有行锁）。

### 位置约定（调用方必须按此判断）

位置 `pos` 是序列下标：

| pos | 含义 |
|---|---|
| `-1` | 第一行**之前**（无当前行） |
| `0 .. n-1` | 当前行 = `RowIDs[pos]` |
| `n` | 最后一行**之后**（无当前行） |

对外展示的“第几行” `row_number`：当前行为 `pos+1`；`after_last(pos=n)` 显示 `n`；
`before_first(pos=-1)` 显示 `0`。

### 每次 FETCH/MOVE 只移动到一个目标位置并返回一行（或边界状态）

导航是纯函数 `Navigate(n, pos, dir, k)`：

| 语句 | 原始目标 |
|---|---|
| `FETCH NEXT` | `pos+1` |
| `FETCH PRIOR` | `pos-1` |
| `FETCH FIRST` | `0` |
| `FETCH LAST` | `n-1` |
| `FETCH ABSOLUTE k` | `k>0 → k-1`；`k=0 → -1`（首行前）；`k<0 → n+k`（`-1`=最后一行） |
| `FETCH RELATIVE k` | `pos+k`（k 可为负） |
| `FETCH k FROM c`（裸数字） | 等价 `RELATIVE k` |

越界**夹到明确边界并返回状态码**（结果仍是 `ok=true`，不是 SQL 错误；调用方看
`cursor.status`）：

- 原始目标 `< -1` → `pos=-1, status=before_first`，消息说明“停在第一行之前 (0/n)”；
- 原始目标 `>= n`（含恰好 `n`）→ `pos=n, status=after_last`，消息说明“停在最后一行之后 (n/n)”；
- 目标在 `[0,n-1]` → `status=row`，随后解析该行。

边界上再取一行的行为**不环绕、不报错**：

- 在 `after_last` 上 `FETCH NEXT`：仍停在 `n`，状态仍 `after_last`，无行；
- 在 `before_first` 上 `FETCH PRIOR`：仍停在 `-1`，状态仍 `before_first`；
- 从边界向结果内移动即正常取行（如 `after_last` 上 `FETCH PRIOR` 取最后一行，
  `before_first` 上 `FETCH NEXT` 取第一行）。

`MOVE` 与 `FETCH` 用同一导航，但不返回行数据（只回游标状态）。

### 目标行消失：`row_gone`

游标序列在 OPEN 时固定，但每行内容在 FETCH 时**实时**按当前事务视图解析。若目标 rowid
对应的链在当前视图下不存在或已是删除墓碑（被本事务其他语句删除、或其他会话已提交删除），
则返回 `status=row_gone`、**位置保持在目标下标不变**、无行数据；消息提示可用
NEXT/PRIOR 离开。这不是错误码，而是游标状态。

### `WHERE CURRENT OF c`（需求 4）

`UPDATE/DELETE ... WHERE CURRENT OF c` 作用于游标当前位置的 rowid，执行前依次校验：

1. 游标存在且已 OPEN，否则 `CURSOR_NOT_FOUND / CURSOR_NOT_OPEN`；
2. 游标基于目标表（否则 `UNKNOWN_TABLE`）；
3. 游标当前确实停在某行（`pos∈[0,n-1]` 且上次状态为 `row`），否则报
   `CURSOR_NOT_OPEN`（“当前停在边界，没有可修改的当前行”）；
4. 该行在当前事务视图下仍存在且未删除，否则 **`CURSOR_ROW_DELETED`**：
   “游标当前行已被本事务的其他语句删除或不可见”；
5. 用游标自己的 `WHERE` 谓词对该行**当前值**重新求值；不满足则
   **`CURSOR_ROW_NO_LONGER_MATCHES`**：“当前行已被修改，不再满足游标查询条件”。

校验通过后才执行修改/删除（同样走行锁与撤销日志）。成功的 `UPDATE CURRENT OF`
若使该行恰好不再满足游标谓词，游标位置不变；此后再次 `CURRENT OF` 会收到第 5 条错误。
通过普通 `UPDATE/DELETE ... WHERE 主键/条件` 改动游标当前行同样会触发上述校验。

## 4. 行锁规则（需求 2、7）

### 锁类型与加锁时机

只有**排他行锁（X）**，key = `表名:rowid`，锁管理器维护 FIFO 等待队列与等待图。

- 普通 `SELECT`：**不加锁**（MVCC 读）。
- 只读游标（`DECLARE c CURSOR FOR SELECT ...`，无 `FOR UPDATE`）：FETCH 不加任何行锁。
- `SELECT ... FOR UPDATE`：对结果集每一行按结果顺序加 X 锁。
- `FOR UPDATE` 游标：**每次 FETCH/MOVE 落到目标行且状态为 row 时，只锁定该目标行**
  （“读到哪一行锁住哪一行”）；跳转跨过的中间行不加锁。重复读到同一行是可重入计数。
- `UPDATE/DELETE`（含 `WHERE CURRENT OF`）：对每个目标 rowid 加 X 锁。
- 显式 `INTEGER PRIMARY KEY` 插入在主键值上也会获取锁，用于与并发删除/重插协调；
  新自动分配 rowid 的插入由表锁 + 唯一索引保证结构安全。

锁等待默认超时 30s（测试用 2–10s），超时返回 `LOCK_TIMEOUT`；入队前做等待图环检测，
若新等待会闭合环，新语句立即收到 `DEADLOCK`（受害者为新请求者），不挂起。

### 锁何时释放

行锁是**事务作用域**，不是语句/游标作用域：

1. `COMMIT` / `ROLLBACK`（整体）：释放该事务全部锁并唤醒 FIFO 队首等待者；
2. `ROLLBACK TO SAVEPOINT sp`：释放**在 sp 水位之后取得**的全部锁（按获取记录逐条
    unwind 重入计数，key 计数归零才真正释放并唤醒等待者）；**在 sp 建立之前已持有
   的锁继续持有**。这保证等待这些“旧锁”的会话仍需等到事务结束或更早的保存点回退；
3. 一条语句失败时，语句级原子回滚会释放该语句自身取得的锁（水位回到语句开始）；
4. `CLOSE CURSOR` **不释放**该游标 FETCH 取得的锁——锁属于事务；网页锁列表的
   `since_savepoint` 标签标明每把锁是“事务开始（早于所有保存点）”还是“保存点 X 之后”。

因此需求 2 的标准场景：

```
A: BEGIN
A: UPDATE t SET ... WHERE id=1;     -- 持有 t:1（sp 之前）
A: SAVEPOINT sp
A: DECLARE c CURSOR FOR SELECT ... WHERE id=2 FOR UPDATE;
A: OPEN c; FETCH NEXT FROM c;      -- 持有 t:2（sp 之后）
B: UPDATE t ... WHERE id=2;         -- 等待 t:2（图上 B→A）
C: UPDATE t ... WHERE id=1;        -- 等待 t:1（图上 C→A）
A: ROLLBACK TO SAVEPOINT sp;       -- 放 t:2；B 继续；t:1 仍在 A 手，C 继续等
A: COMMIT;                          -- 放 t:1；C 继续
```

该场景在 `TestLockWaitSavepointRelease`（引擎直调）与 `TestHTTPLockWaitRelease`
（经 HTTP + 轮询等待图）中均断言通过。

## 5. 存储、索引与可见性的并发说明

- 表数据是 `map[rowid]*RowChain`；索引是有序切片实现的单/复合索引
  （等值二分 + 范围扫描 + 唯一约束），随行版本交换维护，撤销时反向交换。
- 当某表存在“活跃事务中尚未最终化的行修改计数 > 0”时，查询规划器退化为全扫描，
  从而保证 MVCC 可见性在并发写 + 索引就地维护下仍然精确；无未决写时索引可作为
  等值/范围候选，再对可见版本重放完整谓词。
- `INTEGER PRIMARY KEY` 即 rowid 别名：插入给定值则 rowid=该值（重复且链头为活行 →
  `PRIMARY_KEY_VIOLATION`）；删除后链保留墓碑以便撤销，同主键重新插入会复用该链并把
  新版本接在墓碑之后（撤销插入时恢复墓碑头；撤销删除时恢复旧版本），行为与“删除后
  可重插同主键”的 SQL 直觉一致。不允许 `UPDATE` 修改 INTEGER PRIMARY KEY 列。

## 6. 错误码与结果契约

- 任何语句都返回 HTTP 200 + JSON `Result`；业务错误用 `ok=false, code=<稳定码>, error=<中文说明>`，
  不使用 HTTP 状态码表达 SQL 错误（仅会话不存在/请求体非法/基准超时用 4xx/504）。
- 边界游标状态不是错误（`ok=true`，`cursor.status` 为 `before_first/after_last/row_gone`）。
- 随机对拍只比较语义字段（ok、code、列名、行值、affected、游标导航状态/位置/当前行），
  消息文案与耗时不参与比对；两个引擎共用词法/解析/表达式/导航，独立实现执行与存储，
  因此对拍能有效捕获事务与游标语义偏差。

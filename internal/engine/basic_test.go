package engine

import (
	"context"
	"testing"
	"time"
)

func mustExec(t *testing.T, e *Engine, s *Session, sql string) *Result {
	t.Helper()
	r := e.ExecSQL(context.Background(), s, sql)
	if !r.OK {
		t.Fatalf("语句失败: %s (code=%s)\nSQL: %s", r.Error, r.Code, sql)
	}
	return r
}

func expectCode(t *testing.T, e *Engine, s *Session, sql, code string) *Result {
	t.Helper()
	r := e.ExecSQL(context.Background(), s, sql)
	if r.OK || r.Code != code {
		t.Fatalf("期望错误码 %s, 实际 OK=%v code=%s err=%s\nSQL: %s", code, r.OK, r.Code, r.Error, sql)
	}
	return r
}

func newTestEngine(t *testing.T) *Engine {
	t.Helper()
	return NewEngine(WithLockTimeout(3 * time.Second))
}

func cellInt(r *Result, row, col int) int64 {
	return r.Rows[row][col].(int64)
}

// TestCursorScrollBoundaries covers requirement 1: forward/backward scroll,
// absolute/relative jumps, explicit clamping positions and fetch-one semantics.
func TestCursorScrollBoundaries(t *testing.T) {
	e := newTestEngine(t)
	s := e.CreateSession()
	mustExec(t, e, s, "CREATE TABLE cur_t (id INTEGER PRIMARY KEY, grp TEXT, v INTEGER)")
	for i := 1; i <= 5; i++ {
		mustExec(t, e, s, fmtInsert(i))
	}
	mustExec(t, e, s, "BEGIN")
	mustExec(t, e, s, "DECLARE c SCROLL CURSOR FOR SELECT id FROM cur_t ORDER BY id")
	op := mustExec(t, e, s, "OPEN c")
	if op.Cursor.Total != 5 || op.Cursor.Position != -1 || op.Cursor.Status != string(NavBeforeFirst) {
		t.Fatalf("OPEN 后位置错误: %+v", op.Cursor)
	}

	r := mustExec(t, e, s, "FETCH NEXT FROM c")
	if r.Rows[0][0].(int64) != 1 || r.Cursor.Position != 0 || r.Cursor.RowNumber != 1 || r.Cursor.Status != string(NavRow) {
		t.Fatalf("FETCH NEXT 第一次应返回第1行: %+v", r.Cursor)
	}
	r = mustExec(t, e, s, "FETCH NEXT FROM c")
	if r.Rows[0][0].(int64) != 2 || r.Cursor.RowNumber != 2 {
		t.Fatalf("第二次 NEXT 应返回第2行")
	}
	r = mustExec(t, e, s, "FETCH PRIOR FROM c")
	if r.Rows[0][0].(int64) != 1 || r.Cursor.RowNumber != 1 {
		t.Fatalf("PRIOR 应回到第1行")
	}
	r = mustExec(t, e, s, "FETCH FIRST FROM c")
	if r.Rows[0][0].(int64) != 1 {
		t.Fatalf("FIRST 应返回第1行")
	}
	r = mustExec(t, e, s, "FETCH LAST FROM c")
	if r.Rows[0][0].(int64) != 5 || r.Cursor.RowNumber != 5 {
		t.Fatalf("LAST 应返回第5行")
	}
	r = mustExec(t, e, s, "FETCH ABSOLUTE 3 FROM c")
	if r.Rows[0][0].(int64) != 3 || r.Cursor.Position != 2 {
		t.Fatalf("ABSOLUTE 3 应到第3行")
	}
	// Overshoot forward -> clamped to after-last slot n=5 with explicit status.
	r = mustExec(t, e, s, "FETCH ABSOLUTE 10 FROM c")
	if len(r.Rows) != 0 { // boundary outcome carries no row
		t.Fatalf("边界结果不应有行, got %v", r.Rows)
	}
	if r.Cursor.Status != string(NavAfterLast) || r.Cursor.Position != 5 || r.Cursor.RowNumber != 5 {
		t.Fatalf("ABSOLUTE 10 应停在 after_last(pos=5): %+v", r.Cursor)
	}
	if r.Message == "" {
		t.Fatal("越界必须返回明确的文字说明")
	}
	// Fetching one more row at the end stays at after-last (no wrap).
	r = mustExec(t, e, s, "FETCH NEXT FROM c")
	if r.Cursor.Status != string(NavAfterLast) || r.Cursor.Position != 5 {
		t.Fatalf("末端再 NEXT 应仍在 after_last")
	}
	// Big negative relative jump from after-last -> before-first.
	r = mustExec(t, e, s, "FETCH RELATIVE -100 FROM c")
	if r.Cursor.Status != string(NavBeforeFirst) || r.Cursor.Position != -1 {
		t.Fatalf("RELATIVE -100 应夹到 before_first(pos=-1): %+v", r.Cursor)
	}
	r = mustExec(t, e, s, "FETCH NEXT FROM c")
	if r.Rows[0][0].(int64) != 1 {
		t.Fatalf("从 before_first NEXT 应取第1行")
	}
	r = mustExec(t, e, s, "FETCH ABSOLUTE 0 FROM c")
	if r.Cursor.Status != string(NavBeforeFirst) || r.Cursor.Position != -1 {
		t.Fatalf("ABSOLUTE 0 约定为第一行之前")
	}
	r = mustExec(t, e, s, "FETCH ABSOLUTE -1 FROM c")
	if r.Rows[0][0].(int64) != 5 {
		t.Fatalf("ABSOLUTE -1 应是最后一行")
	}
	r = mustExec(t, e, s, "FETCH RELATIVE 2 FROM c") // from last (pos4) +2 -> overshoot
	if r.Cursor.Status != string(NavAfterLast) || r.Cursor.Position != 5 {
		t.Fatalf("从最后一行 RELATIVE +2 应到 after_last")
	}
	// MOVE navigates but returns no row payload.
	r = mustExec(t, e, s, "MOVE PRIOR FROM c")
	if len(r.Rows) != 0 || r.Cursor.Status != string(NavRow) || r.Cursor.RowID != 5 {
		t.Fatalf("MOVE PRIOR 应只移动到第5行且不返回行数据: %+v", r.Cursor)
	}

	// Empty result cursor boundaries.
	mustExec(t, e, s, "DECLARE c0 CURSOR FOR SELECT id FROM cur_t WHERE id > 100 ORDER BY id")
	mustExec(t, e, s, "OPEN c0")
	r = mustExec(t, e, s, "FETCH NEXT FROM c0")
	if r.Cursor.Status != string(NavAfterLast) || r.Cursor.Position != 0 || r.Cursor.Total != 0 {
		t.Fatalf("空结果 NEXT 应在 after_last(pos=0): %+v", r.Cursor)
	}
	r = mustExec(t, e, s, "FETCH PRIOR FROM c0")
	if r.Cursor.Status != string(NavBeforeFirst) || r.Cursor.Position != -1 {
		t.Fatalf("空结果 PRIOR 应在 before_first(pos=-1)")
	}
	mustExec(t, e, s, "ROLLBACK")
}

func fmtInsert(i int) string {
	return "INSERT INTO cur_t (id,grp,v) VALUES (" + itoa(int64(i)) + ",'g'," + itoa(int64(i*10)) + ")"
}

// TestCursorCurrentRowMutation covers requirement 4: CURRENT OF update/delete
// and the two explicit error conditions.
func TestCursorCurrentRowMutation(t *testing.T) {
	e := newTestEngine(t)
	s := e.CreateSession()
	mustExec(t, e, s, "CREATE TABLE cur2 (id INTEGER PRIMARY KEY, flag TEXT, v INTEGER)")
	mustExec(t, e, s, "INSERT INTO cur2 VALUES (1,'X',0)")
	mustExec(t, e, s, "INSERT INTO cur2 VALUES (2,'X',0)")
	mustExec(t, e, s, "INSERT INTO cur2 VALUES (3,'Y',0)")
	mustExec(t, e, s, "BEGIN")

	// Current row changed out of the cursor predicate -> explicit error.
	mustExec(t, e, s, "DECLARE c1 CURSOR FOR SELECT id, flag FROM cur2 WHERE flag='X' ORDER BY id")
	mustExec(t, e, s, "OPEN c1")
	r := mustExec(t, e, s, "FETCH NEXT FROM c1")
	if r.Rows[0][0].(int64) != 1 {
		t.Fatal("c1 首行应为 id=1")
	}
	mustExec(t, e, s, "UPDATE cur2 SET flag='Y' WHERE id=1")
	expectCode(t, e, s, "DELETE FROM cur2 WHERE CURRENT OF c1", ErrCursorRowNoLongerMatches)
	expectCode(t, e, s, "UPDATE cur2 SET v=1 WHERE CURRENT OF c1", ErrCursorRowNoLongerMatches)

	// Current row deleted by another statement -> explicit deleted error.
	mustExec(t, e, s, "DECLARE c2 CURSOR FOR SELECT id FROM cur2 ORDER BY id")
	mustExec(t, e, s, "OPEN c2")
	mustExec(t, e, s, "FETCH NEXT FROM c2") // id=1
	mustExec(t, e, s, "DELETE FROM cur2 WHERE id=1")
	expectCode(t, e, s, "UPDATE cur2 SET v=5 WHERE CURRENT OF c2", ErrCursorRowDeleted)
	expectCode(t, e, s, "DELETE FROM cur2 WHERE CURRENT OF c2", ErrCursorRowDeleted)

	// Happy path: update then delete the cursor's current row.
	mustExec(t, e, s, "DECLARE c3 CURSOR FOR SELECT id,v FROM cur2 WHERE id >= 2 ORDER BY id")
	mustExec(t, e, s, "OPEN c3")
	r = mustExec(t, e, s, "FETCH FIRST FROM c3")
	if r.Rows[0][0].(int64) != 2 {
		t.Fatal("c3 首行应为 id=2")
	}
	r = mustExec(t, e, s, "UPDATE cur2 SET v=99 WHERE CURRENT OF c3")
	if r.Affected != 1 {
		t.Fatalf("CURRENT OF 更新应影响 1 行, got %d", r.Affected)
	}
	r = mustExec(t, e, s, "SELECT v FROM cur2 WHERE id=2")
	if r.Rows[0][0].(int64) != 99 {
		t.Fatal("CURRENT OF 更新未生效")
	}
	r = mustExec(t, e, s, "DELETE FROM cur2 WHERE CURRENT OF c3")
	if r.Affected != 1 {
		t.Fatalf("CURRENT OF 删除应影响 1 行")
	}
	r = mustExec(t, e, s, "SELECT id FROM cur2 ORDER BY id")
	for _, row := range r.Rows {
		if row[0].(int64) == 2 {
			t.Fatal("CURRENT OF 删除后 id=2 仍存在")
		}
	}
	// Navigating onto a deleted target reports row_gone without moving.
	mustExec(t, e, s, "DECLARE c4 CURSOR FOR SELECT id FROM cur2 ORDER BY id")
	mustExec(t, e, s, "OPEN c4")
	mustExec(t, e, s, "FETCH FIRST FROM c4") // id=3 (id1 deleted, id2 deleted)
	mustExec(t, e, s, "DELETE FROM cur2 WHERE id=3")
	r = mustExec(t, e, s, "FETCH FIRST FROM c4") // target index0 rid? c4 list was [1,2,3] at open
	// c4 opened before deletes: its sequence is [1,2,3]; FIRST -> pos0 rid1 gone.
	if r.Cursor.Status != string(NavRowGone) {
		t.Fatalf("指向已删除行应返回 row_gone, got %s", r.Cursor.Status)
	}
	if r.Cursor.Position != 0 {
		t.Fatal("row_gone 时位置应保持在目标索引")
	}
	mustExec(t, e, s, "ROLLBACK")
}

// TestSavepointReleaseMerge covers requirement 3 and rollback-to semantics.
func TestSavepointReleaseMerge(t *testing.T) {
	e := newTestEngine(t)
	s := e.CreateSession()
	mustExec(t, e, s, "CREATE TABLE sp_t (id INTEGER PRIMARY KEY, v TEXT)")
	mustExec(t, e, s, "INSERT INTO sp_t VALUES (1,'base')")

	// Rollback to an earlier savepoint undoes later updates even after a
	// later savepoint was released.
	mustExec(t, e, s, "BEGIN")
	mustExec(t, e, s, "SAVEPOINT sp1")
	mustExec(t, e, s, "UPDATE sp_t SET v='one' WHERE id=1")
	mustExec(t, e, s, "SAVEPOINT sp2")
	mustExec(t, e, s, "UPDATE sp_t SET v='two' WHERE id=1")
	mustExec(t, e, s, "RELEASE SAVEPOINT sp2")
	mustExec(t, e, s, "ROLLBACK TO SAVEPOINT sp1")
	r := mustExec(t, e, s, "SELECT v FROM sp_t WHERE id=1")
	if r.Rows[0][0] != "base" {
		t.Fatalf("回退到 sp1 后应为 base, got %v", r.Rows[0][0])
	}
	mustExec(t, e, s, "COMMIT")
	r = mustExec(t, e, s, "SELECT v FROM sp_t WHERE id=1")
	if r.Rows[0][0] != "base" {
		t.Fatal("提交后应仍是 base")
	}

	// Released savepoint's changes merge into the parent and survive commit.
	s2 := e.CreateSession()
	mustExec(t, e, s2, "BEGIN")
	mustExec(t, e, s2, "SAVEPOINT a")
	mustExec(t, e, s2, "UPDATE sp_t SET v='x' WHERE id=1")
	mustExec(t, e, s2, "SAVEPOINT b")
	mustExec(t, e, s2, "UPDATE sp_t SET v='y' WHERE id=1")
	mustExec(t, e, s2, "RELEASE SAVEPOINT b")
	mustExec(t, e, s2, "COMMIT")
	r = mustExec(t, e, s, "SELECT v FROM sp_t WHERE id=1")
	if r.Rows[0][0] != "y" {
		t.Fatalf("RELEASE 后修改应并入顶层并随提交保留, got %v", r.Rows[0][0])
	}

	// Missing savepoint is a clear error.
	s3 := e.CreateSession()
	mustExec(t, e, s3, "BEGIN")
	expectCode(t, e, s3, "ROLLBACK TO SAVEPOINT nope", ErrSavepointNotFound)
	expectCode(t, e, s3, "RELEASE SAVEPOINT nope", ErrSavepointNotFound)
	mustExec(t, e, s3, "ROLLBACK")
}

// TestHoldCursorSurvivesCommit covers requirement 6.
func TestHoldCursorSurvivesCommit(t *testing.T) {
	e := newTestEngine(t)
	s := e.CreateSession()
	mustExec(t, e, s, "CREATE TABLE h_t (id INTEGER PRIMARY KEY, label TEXT)")
	for i := 1; i <= 3; i++ {
		mustExec(t, e, s, "INSERT INTO h_t VALUES ("+itoa(int64(i))+",'l"+itoa(int64(i))+"')")
	}
	mustExec(t, e, s, "BEGIN")
	mustExec(t, e, s, "DECLARE hc WITH HOLD CURSOR FOR SELECT id FROM h_t ORDER BY id")
	mustExec(t, e, s, "OPEN hc")
	r := mustExec(t, e, s, "FETCH NEXT FROM hc")
	if r.Rows[0][0].(int64) != 1 {
		t.Fatal("HOLD 游标首次读取应为 id=1")
	}
	mustExec(t, e, s, "COMMIT")
	st := s.State()
	if st.InTx {
		t.Fatal("COMMIT 后不应在事务中")
	}
	found := false
	for _, c := range st.Cursors {
		if c.Name == "hc" && c.State == "open" && c.Hold {
			found = true
		}
	}
	if !found {
		t.Fatalf("COMMIT 后 WITH HOLD 游标应保留且打开: %+v", st.Cursors)
	}
	// Continue reading after commit in autocommit mode.
	r = mustExec(t, e, s, "FETCH NEXT FROM hc")
	if r.Rows[0][0].(int64) != 2 {
		t.Fatalf("提交后 HOLD 游标应继续读到 id=2, got %v", r.Rows)
	}
	r = mustExec(t, e, s, "FETCH NEXT FROM hc")
	if r.Rows[0][0].(int64) != 3 {
		t.Fatal("应读到 id=3")
	}
	r = mustExec(t, e, s, "FETCH NEXT FROM hc")
	if r.Cursor.Status != string(NavAfterLast) {
		t.Fatal("HOLD 游标读完应到 after_last")
	}

	// ROLLBACK (transaction abandoned) closes even HOLD cursors.
	mustExec(t, e, s, "BEGIN")
	mustExec(t, e, s, "DECLARE hc2 WITH HOLD CURSOR FOR SELECT id FROM h_t ORDER BY id")
	mustExec(t, e, s, "OPEN hc2")
	mustExec(t, e, s, "FETCH NEXT FROM hc2")
	mustExec(t, e, s, "ROLLBACK")
	expectCode(t, e, s, "FETCH NEXT FROM hc2", ErrCursorNotFound)

	// HOLD + FOR UPDATE is rejected with a clear rule.
	mustExec(t, e, s, "BEGIN")
	expectCode(t, e, s, "DECLARE hf WITH HOLD CURSOR FOR SELECT id FROM h_t FOR UPDATE", ErrHoldForUpdate)
	mustExec(t, e, s, "ROLLBACK")
}

// TestCursorLockModesAndWatermark covers requirement 7 and the in-session
// lock-watermark part of requirement 2. Cross-session release is in
// TestLockWaitSavepointRelease.
func TestCursorLockModesAndWatermark(t *testing.T) {
	e := newTestEngine(t)
	s := e.CreateSession()
	mustExec(t, e, s, "CREATE TABLE lk_t (id INTEGER PRIMARY KEY, v INTEGER)")
	mustExec(t, e, s, "INSERT INTO lk_t VALUES (1,0)")
	mustExec(t, e, s, "INSERT INTO lk_t VALUES (2,0)")
	mustExec(t, e, s, "BEGIN")
	// Lock row 1 before the savepoint via DML.
	mustExec(t, e, s, "UPDATE lk_t SET v=10 WHERE id=1")
	mustExec(t, e, s, "SAVEPOINT sp0")
	// FOR UPDATE cursor locks row 2 as it is fetched (after the savepoint).
	mustExec(t, e, s, "DECLARE fc CURSOR FOR SELECT id FROM lk_t WHERE id=2 FOR UPDATE")
	mustExec(t, e, s, "OPEN fc")
	mustExec(t, e, s, "FETCH NEXT FROM fc")

	st := s.State()
	byRes := map[string]HeldLock{}
	for _, l := range st.Locks {
		byRes[l.Resource] = l
	}
	if _, ok := byRes["lk_t:1"]; !ok {
		t.Fatalf("应持有 lk_t:1 锁: %+v", st.Locks)
	}
	if _, ok := byRes["lk_t:2"]; !ok {
		t.Fatalf("FOR UPDATE FETCH 后应持有 lk_t:2 锁: %+v", st.Locks)
	}
	if byRes["lk_t:1"].SinceSavepoint != "事务开始 (早于所有保存点)" {
		t.Fatalf("lk_t:1 应标记为早于保存点, got %q", byRes["lk_t:1"].SinceSavepoint)
	}
	if !contains(byRes["lk_t:2"].SinceSavepoint, "sp0") {
		t.Fatalf("lk_t:2 应标记为 sp0 之后取得, got %q", byRes["lk_t:2"].SinceSavepoint)
	}

	// Roll back to sp0: the post-savepoint lock (row2) is released; the
	// pre-savepoint lock (row1) is retained.
	mustExec(t, e, s, "ROLLBACK TO SAVEPOINT sp0")
	st = s.State()
	if len(st.Locks) != 1 || st.Locks[0].Resource != "lk_t:1" {
		t.Fatalf("回退 sp0 后应只剩 lk_t:1 锁, got %+v", st.Locks)
	}
	// The pre-savepoint update itself survived.
	r := mustExec(t, e, s, "SELECT v FROM lk_t WHERE id=1")
	if r.Rows[0][0].(int64) != 10 {
		t.Fatal("保存点之前的修改应保留")
	}
	mustExec(t, e, s, "COMMIT")
	if len(s.State().Locks) != 0 {
		t.Fatal("COMMIT 后锁应全部释放")
	}

	// Read-only cursor takes no row locks.
	s2 := e.CreateSession()
	mustExec(t, e, s2, "BEGIN")
	mustExec(t, e, s2, "DECLARE rc CURSOR FOR SELECT id FROM lk_t ORDER BY id")
	mustExec(t, e, s2, "OPEN rc")
	mustExec(t, e, s2, "FETCH NEXT FROM rc")
	mustExec(t, e, s2, "FETCH NEXT FROM rc")
	if len(s2.State().Locks) != 0 {
		t.Fatalf("只读游标不应加行锁: %+v", s2.State().Locks)
	}
	mustExec(t, e, s2, "COMMIT")

	// Plain SELECT ... FOR UPDATE locks every result row.
	s3 := e.CreateSession()
	mustExec(t, e, s3, "BEGIN")
	mustExec(t, e, s3, "SELECT id FROM lk_t WHERE id >= 1 FOR UPDATE")
	if len(s3.State().Locks) != 2 {
		t.Fatalf("SELECT FOR UPDATE 应锁 2 行, got %+v", s3.State().Locks)
	}
	mustExec(t, e, s3, "ROLLBACK")
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// TestCRUDIndexesAndConstraints exercises DDL, index usage and constraints.
func TestCRUDIndexesAndConstraints(t *testing.T) {
	e := newTestEngine(t)
	s := e.CreateSession()
	mustExec(t, e, s, "CREATE TABLE ships (ship_id INTEGER PRIMARY KEY, name TEXT NOT NULL, flag TEXT, tonnage REAL)")
	mustExec(t, e, s, "CREATE INDEX idx_flag ON ships(flag)")
	mustExec(t, e, s, "INSERT INTO ships VALUES (1,'远洋1','中国',1234.5)")
	mustExec(t, e, s, "INSERT INTO ships VALUES (2,'海鲸2','巴拿马',999)")
	// Index is used for an equality lookup when no uncommitted writes exist.
	r := mustExec(t, e, s, "SELECT ship_id FROM ships WHERE flag = '中国'")
	if r.IndexUsed != "idx_flag" {
		t.Fatalf("等值查询应使用 idx_flag, got IndexUsed=%q", r.IndexUsed)
	}
	if len(r.Rows) != 1 || r.Rows[0][0].(int64) != 1 {
		t.Fatal("索引查询结果错误")
	}
	// Range via index.
	r = mustExec(t, e, s, "SELECT ship_id FROM ships WHERE tonnage > 1000 ORDER BY ship_id")
	if len(r.Rows) != 1 || r.Rows[0][0].(int64) != 1 {
		t.Fatal("范围查询结果错误")
	}
	// PK violation.
	expectCode(t, e, s, "INSERT INTO ships VALUES (1,'dup','中国',1)", ErrPKViolation)
	// NOT NULL.
	expectCode(t, e, s, "INSERT INTO ships (ship_id,flag) VALUES (3,'中国')", ErrNotNull)
	// Unknown table/column.
	expectCode(t, e, s, "SELECT * FROM nope", ErrUnknownTable)
	expectCode(t, e, s, "SELECT badcol FROM ships", ErrUnknownColumn)
	// Update/delete.
	r = mustExec(t, e, s, "UPDATE ships SET flag='新加坡' WHERE ship_id=2")
	if r.Affected != 1 {
		t.Fatal("update affected")
	}
	r = mustExec(t, e, s, "DELETE FROM ships WHERE ship_id=2")
	if r.Affected != 1 {
		t.Fatal("delete affected")
	}
	// Unknown column in select list.
	expectCode(t, e, s, "SELECT no_such_col FROM ships", ErrUnknownColumn)
	// DROP INDEX then DROP TABLE.
	mustExec(t, e, s, "DROP INDEX idx_flag")
	mustExec(t, e, s, "DROP TABLE ships")
	expectCode(t, e, s, "SELECT * FROM ships", ErrUnknownTable)
}

// TestSavepointTenThousand verifies requirement 5 at scale: tens of thousands
// of savepoints with flat setup cost and correct rollback.
func TestSavepointTenThousand(t *testing.T) {
	e := newTestEngine(t)
	s := e.CreateSession()
	mustExec(t, e, s, "CREATE TABLE scale_t (id INTEGER PRIMARY KEY)")
	mustExec(t, e, s, "BEGIN")
	const N = 12000
	start := time.Now()
	for i := 0; i < N; i++ {
		r := e.ExecSQL(context.Background(), s, "SAVEPOINT sp_"+itoa(int64(i)))
		if !r.OK {
			t.Fatalf("savepoint %d failed: %s", i, r.Error)
		}
	}
	setupCost := time.Since(start)
	t.Logf("建立 %d 个保存点总耗时 %v (均 %v/个)", N, setupCost, setupCost/time.Duration(N))
	if setupCost > 10*time.Second {
		t.Fatalf("一万二保存点建立过慢: %v", setupCost)
	}
	// O(1) rollback to the first frame.
	start = time.Now()
	mustExec(t, e, s, "ROLLBACK TO SAVEPOINT sp_0")
	rbCost := time.Since(start)
	t.Logf("回退到第一个保存点耗时 %v", rbCost)
	if rbCost > 2*time.Second {
		t.Fatalf("回退耗时随保存点数量异常增长: %v", rbCost)
	}
	st := s.State()
	if len(st.Savepoints) != 1 || st.Savepoints[0].Name != "sp_0" {
		t.Fatalf("回退后应只剩 sp_0 帧, got %d", len(st.Savepoints))
	}
	mustExec(t, e, s, "COMMIT")
}

// TestBenchmarkReportRuns ensures the benchmark endpoint payload works and
// reports flat-ish real-engine numbers.
func TestBenchmarkReportRuns(t *testing.T) {
	rep := RunSavepointBenchmarks([]int{100, 1000, 4000})
	if len(rep.Points) != 3 {
		t.Fatalf("bench points = %d", len(rep.Points))
	}
	for _, p := range rep.Points {
		if p.SetNsPerOp <= 0 || p.ReleaseNsPerOp <= 0 || p.RollbackNs <= 0 || p.DumbSetNsPerOp <= 0 {
			t.Fatalf("bench point invalid: %+v", p)
		}
	}
	// Our O(1) set cost at 4000 should be in the same order as at 100
	// (generous ratio to avoid flaky CI).
	ratio := rep.Points[2].SetNsPerOp / rep.Points[0].SetNsPerOp
	t.Logf("SAVEPOINT ns/op: n=100 %.1f, n=1000 %.1f, n=4000 %.1f (ratio %.2f); dumb n=4000 %.1f",
		rep.Points[0].SetNsPerOp, rep.Points[1].SetNsPerOp, rep.Points[2].SetNsPerOp, ratio, rep.Points[2].DumbSetNsPerOp)
	if ratio > 25 {
		t.Fatalf("SAVEPOINT 单耗随保存点数量显著增长: ratio=%.2f", ratio)
	}
}

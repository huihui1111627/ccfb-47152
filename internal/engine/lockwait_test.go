package engine

import (
	"context"
	"testing"
	"time"
)

// waitForEdge polls the lock graph until an edge on resource appears or the
// deadline expires.
func waitForEdge(t *testing.T, e *Engine, resource string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, ed := range e.Graph().Edges {
			if ed.Resource == resource {
				return
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待锁边 %s 超时; 当前图: %+v", resource, e.Graph().Edges)
}

func edgeExists(e *Engine, resource, waiterSess, holderSess string) bool {
	for _, ed := range e.Graph().Edges {
		if ed.Resource == resource && ed.WaiterSess == waiterSess && ed.HolderSess == holderSess {
			return true
		}
	}
	return false
}

// TestLockWaitSavepointRelease is the dedicated scenario from the requirement:
// a lock acquired AFTER a savepoint is released by ROLLBACK TO that savepoint
// and unblocks the waiter; a lock held BEFORE the savepoint survives and keeps
// its waiter blocked until the transaction commits.
func TestLockWaitSavepointRelease(t *testing.T) {
	e := NewEngine(WithLockTimeout(10 * time.Second))
	ctx := context.Background()
	admin := e.CreateSession()
	mustExec(t, e, admin, "CREATE TABLE locktest (id INTEGER PRIMARY KEY, v INTEGER)")
	mustExec(t, e, admin, "INSERT INTO locktest VALUES (1,0)")
	mustExec(t, e, admin, "INSERT INTO locktest VALUES (2,0)")

	A := e.CreateSession()
	mustExec(t, e, A, "BEGIN")
	// Row 1 lock is acquired BEFORE the savepoint.
	mustExec(t, e, A, "UPDATE locktest SET v=10 WHERE id=1")
	mustExec(t, e, A, "SAVEPOINT sp")
	// Cursor FOR UPDATE fetches row 2: its lock is acquired AFTER sp.
	mustExec(t, e, A, "DECLARE ca CURSOR FOR SELECT id,v FROM locktest WHERE id=2 FOR UPDATE")
	mustExec(t, e, A, "OPEN ca")
	mustExec(t, e, A, "FETCH NEXT FROM ca")

	// B1 waits on row 2 (the post-savepoint lock).
	B1 := e.CreateSession()
	b1Done := make(chan *Result, 1)
	go func() {
		if r := e.ExecSQL(ctx, B1, "BEGIN"); !r.OK {
			b1Done <- r
			return
		}
		if r := e.ExecSQL(ctx, B1, "UPDATE locktest SET v=20 WHERE id=2"); !r.OK {
			b1Done <- r
			return
		}
		b1Done <- e.ExecSQL(ctx, B1, "COMMIT")
	}()
	waitForEdge(t, e, "locktest:2", 3*time.Second)
	if !edgeExists(e, "locktest:2", B1.ID, A.ID) {
		t.Fatalf("应存在 B1 -> A on locktest:2: %+v", e.Graph().Edges)
	}

	// B2 waits on row 1 (the pre-savepoint lock).
	B2 := e.CreateSession()
	b2Done := make(chan *Result, 1)
	go func() {
		e.ExecSQL(ctx, B2, "BEGIN")
		if r := e.ExecSQL(ctx, B2, "UPDATE locktest SET v=20 WHERE id=1"); !r.OK {
			b2Done <- r
			return
		}
		e.ExecSQL(ctx, B2, "COMMIT")
		b2Done <- &Result{OK: true}
	}()
	waitForEdge(t, e, "locktest:1", 3*time.Second)
	if !edgeExists(e, "locktest:1", B2.ID, A.ID) {
		t.Fatalf("应存在 B2 -> A on locktest:1: %+v", e.Graph().Edges)
	}

	// Neither waiter may have proceeded while A holds both locks.
	select {
	case r := <-b1Done:
		t.Fatalf("B1 在回退前不应完成: %+v", r)
	case r := <-b2Done:
		t.Fatalf("B2 在回退前不应完成: %+v", r)
	case <-time.After(200 * time.Millisecond):
	}

	// ROLLBACK TO sp releases exactly the post-sp lock (row 2).
	mustExec(t, e, A, "ROLLBACK TO SAVEPOINT sp")

	select {
	case r := <-b1Done:
		if !r.OK {
			t.Fatalf("回退释放 row2 锁后 B1 应成功: code=%s err=%s", r.Code, r.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("B1 在 A ROLLBACK TO sp 后仍未获得 row2 锁")
	}
	r := mustExec(t, e, admin, "SELECT v FROM locktest WHERE id=2")
	if r.Rows[0][0].(int64) != 20 {
		t.Fatalf("row2 最终应为 B1 提交的 20, got %v", r.Rows[0][0])
	}

	// B2 must still be blocked on row 1.
	select {
	case r := <-b2Done:
		t.Fatalf("sp 之前的 row1 锁应继续持有, B2 不应完成: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if !edgeExists(e, "locktest:1", B2.ID, A.ID) {
		t.Fatalf("回退后应仍有 B2 -> A on locktest:1: %+v", e.Graph().Edges)
	}

	// A's pre-sp update survived the savepoint rollback.
	r = mustExec(t, e, A, "SELECT v FROM locktest WHERE id=1")
	if r.Rows[0][0].(int64) != 10 {
		t.Fatalf("sp 之前的修改应保留为 10, got %v", r.Rows[0][0])
	}

	// COMMIT releases row 1; B2 proceeds and commits.
	mustExec(t, e, A, "COMMIT")
	select {
	case r := <-b2Done:
		if !r.OK {
			t.Fatalf("A 提交后 B2 应成功: code=%s err=%s", r.Code, r.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("B2 在 A COMMIT 后仍未完成")
	}
	r = mustExec(t, e, admin, "SELECT v FROM locktest WHERE id=1")
	if r.Rows[0][0].(int64) != 20 {
		t.Fatalf("row1 最终应为 B2 提交的 20 (A 的 10 被覆盖), got %v", r.Rows[0][0])
	}

	// Wait for the wait-for graph to drain.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(e.Graph().Edges) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if edges := e.Graph().Edges; len(edges) != 0 {
		t.Fatalf("全部结束后锁等待图应为空: %+v", edges)
	}
}

// TestDeadlockDetection builds a cycle A->B->A and asserts the newcomer is
// aborted with DEADLOCK instead of hanging.
func TestDeadlockDetection(t *testing.T) {
	e := NewEngine(WithLockTimeout(5 * time.Second))
	ctx := context.Background()
	admin := e.CreateSession()
	mustExec(t, e, admin, "CREATE TABLE dl (id INTEGER PRIMARY KEY, v INTEGER)")
	mustExec(t, e, admin, "INSERT INTO dl VALUES (1,0)")
	mustExec(t, e, admin, "INSERT INTO dl VALUES (2,0)")

	A := e.CreateSession()
	B := e.CreateSession()
	mustExec(t, e, A, "BEGIN")
	mustExec(t, e, A, "UPDATE dl SET v=1 WHERE id=1") // A holds 1
	mustExec(t, e, B, "BEGIN")
	mustExec(t, e, B, "UPDATE dl SET v=1 WHERE id=2") // B holds 2

	aCh := make(chan *Result, 1)
	go func() {
		aCh <- e.ExecSQL(ctx, A, "UPDATE dl SET v=2 WHERE id=2") // A waits on B's 2
	}()
	waitForEdge(t, e, "dl:2", 3*time.Second)

	// B now tries row 1 held by A, closing the cycle -> B is aborted.
	r := e.ExecSQL(ctx, B, "UPDATE dl SET v=2 WHERE id=1")
	if r.OK || r.Code != ErrDeadlock {
		t.Fatalf("期望 DEADLOCK 错误, got OK=%v code=%s err=%s", r.OK, r.Code, r.Error)
	}

	// Rolling B back releases row 2; A's waiting update then completes.
	mustExec(t, e, B, "ROLLBACK")
	select {
	case ar := <-aCh:
		if !ar.OK {
			t.Fatalf("B 回滚后 A 的等待更新应成功: code=%s err=%s", ar.Code, ar.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("A 在死锁受害者回滚后仍未获得 dl:2")
	}
	mustExec(t, e, A, "ROLLBACK")
}

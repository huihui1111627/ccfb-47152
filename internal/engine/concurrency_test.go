package engine

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"
)

// expectedStressCodes are error codes the random concurrent workload may
// legitimately produce (lock contention, deadlock, constraint/cursor rules).
// Anything else (especially INTERNAL) fails the test.
var expectedStressCodes = map[string]bool{
	ErrLockTimeout:              true,
	ErrDeadlock:                 true,
	ErrUniqueViolation:          true,
	ErrPKViolation:              true,
	ErrNotNull:                  true,
	ErrType:                     true,
	ErrCursorRowDeleted:         true,
	ErrCursorRowNoLongerMatches: true,
	ErrCursorNotFound:           true,
	ErrCursorNotOpen:            true,
	ErrCursorAlreadyOpen:        true,
	ErrSavepointNotFound:        true,
	ErrTableHasCursors:          true,
	ErrHoldForUpdate:            true,
	ErrUnsupported:              true,
	ErrParse:                    true,
	ErrUnknownColumn:            true,
	ErrUnknownTable:             true,
	ErrUnknownIndex:             true,
	ErrIndexExists:              true,
	ErrTableExists:              true,
}

// TestConcurrentRandomSessions runs many sessions in the same process against
// one engine with fixed-seed random ship-registry workloads: savepoints,
// rollback-to/release, commit/rollback, scrollable cursors with read-modify-
// write and FOR UPDATE locking. It checks for panics, unexpected error codes,
// hangs and leftover lock waits. Run with -race in CI.
func TestConcurrentRandomSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping concurrency stress")
	}
	e := NewEngine(WithLockTimeout(2 * time.Second))
	ctx := context.Background()
	setup := ShipSetupSQL(rand.New(rand.NewSource(777)), 200)
	admin := e.CreateSession()
	if r := e.ExecSQL(ctx, admin, setup); !r.OK {
		t.Fatalf("并发压测建库失败: %s", r.Error)
	}

	const G = 12
	const Steps = 140
	var wg sync.WaitGroup
	errCh := make(chan string, 128)

	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					errCh <- fmt.Sprintf("goroutine %d panic: %v", g, rec)
				}
			}()
			s := e.CreateSession()
			_, script := GenerateScript(GenConfig{
				Seed:   int64(1000 + g*97),
				Ships:  200,
				Steps:  Steps,
				IDBase: int64(200 + g*100000),
			})
			for i, sql := range script {
				r := e.ExecSQL(ctx, s, sql)
				if !r.OK && !expectedStressCodes[r.Code] {
					errCh <- fmt.Sprintf("g=%d stmt=%d 未预期错误 code=%s err=%s\nSQL: %s", g, i, r.Code, r.Error, sql)
					return
				}
			}
			e.ExecSQL(ctx, s, "ROLLBACK")
		}(g)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(180 * time.Second):
		t.Fatal("并发压测在 180s 内未完成 (疑似锁死/挂起)")
	}
	close(errCh)
	for msg := range errCh {
		t.Error(msg)
	}

	// All sessions finished their scripts with a final ROLLBACK; the wait graph
	// must be empty and no lock manager state should remain.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(e.Graph().Edges) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if edges := e.Graph().Edges; len(edges) != 0 {
		t.Fatalf("压测结束后仍有锁等待边: %+v", edges)
	}
}

// TestConcurrentSavepointStorm hammers thousands of savepoints across several
// concurrent sessions to exercise the O(1) stack under contention.
func TestConcurrentSavepointStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping savepoint storm")
	}
	e := NewEngine(WithLockTimeout(5 * time.Second))
	ctx := context.Background()
	admin := e.CreateSession()
	mustExec(t, e, admin, "CREATE TABLE storm (id INTEGER PRIMARY KEY, n INTEGER)")
	mustExec(t, e, admin, "INSERT INTO storm VALUES (1,0)")

	const G = 6
	var wg sync.WaitGroup
	errCh := make(chan string, 32)
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					errCh <- fmt.Sprintf("storm g=%d panic: %v", g, rec)
				}
			}()
			s := e.CreateSession()
			if r := e.ExecSQL(ctx, s, "BEGIN"); !r.OK {
				errCh <- fmt.Sprintf("g=%d begin: %s", g, r.Error)
				return
			}
			for i := 0; i < 3000; i++ {
				sql := fmt.Sprintf("SAVEPOINT st_%d_%d", g, i)
				if r := e.ExecSQL(ctx, s, sql); !r.OK {
					errCh <- fmt.Sprintf("g=%d sp %d: %s", g, i, r.Error)
					return
				}
				if i%50 == 0 {
					e.ExecSQL(ctx, s, fmt.Sprintf("UPDATE storm SET n=%d WHERE id=1", i))
				}
				if i%200 == 100 && i > 0 {
					e.ExecSQL(ctx, s, fmt.Sprintf("ROLLBACK TO SAVEPOINT st_%d_%d", g, i-50))
				}
			}
			if r := e.ExecSQL(ctx, s, "ROLLBACK"); !r.OK {
				errCh <- fmt.Sprintf("g=%d rollback: %s", g, r.Error)
			}
		}(g)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(120 * time.Second):
		t.Fatal("保存点风暴超时")
	}
	close(errCh)
	for msg := range errCh {
		t.Error(msg)
	}
}

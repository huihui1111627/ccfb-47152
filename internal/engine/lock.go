package engine

import (
	"context"
	"sync"
	"time"
)

// Resource key for a row lock. Only exclusive row locks exist: every writer
// (INSERT/UPDATE/DELETE) and every FOR UPDATE cursor fetch takes one.
// Read-only cursors and plain SELECTs take none (MVCC reads).
type LockKey struct {
	Table string
	RowID int64
}

func (k LockKey) String() string { return k.Table + ":" + itoa(k.RowID) }

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

type lockHolder struct {
	ownerTx int64
	count   int // reentrant acquisitions by the same transaction
}

type lockWaiter struct {
	txID int64
	key  string
	ch   chan struct{}
}

// LockManager is a process-wide row lock manager. It also maintains the
// wait-for graph used by the web UI and for deadlock detection.
type LockManager struct {
	mu       sync.Mutex
	locks    map[string]*lockHolder
	waiters  map[string][]*lockWaiter // resource key -> FIFO queue
	waitsFor map[int64]string         // txID -> resource key it is waiting on
	timeout  time.Duration
}

func NewLockManager(timeout time.Duration) *LockManager {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &LockManager{
		locks:    make(map[string]*lockHolder),
		waiters:  make(map[string][]*lockWaiter),
		waitsFor: make(map[int64]string),
		timeout:  timeout,
	}
}

// Acquire grants the row lock for tx. Reentrant acquisition by the same tx is
// counted; the caller records one LockAcq per successful call so savepoint
// watermarks can release exactly the acquisitions made after a mark.
func (lm *LockManager) Acquire(ctx context.Context, tx *Tx, key LockKey) error {
	ks := key.String()

	lm.mu.Lock()
	if h, ok := lm.locks[ks]; ok && h.ownerTx == tx.ID {
		h.count++
		tx.noteLockAcq(ks)
		lm.mu.Unlock()
		return nil
	}
	if h, ok := lm.locks[ks]; ok {
		// Deadlock detection before queueing: if granting this wait would
		// close a cycle in the wait-for graph, abort the newcomer.
		if lm.wouldCycleLocked(tx.ID, h.ownerTx) {
			lm.mu.Unlock()
			return dbErr(ErrDeadlock, "检测到死锁: 事务 %d 等待 %s (持有者事务 %d), 已中止当前语句", tx.ID, ks, h.ownerTx)
		}
		w := &lockWaiter{txID: tx.ID, key: ks, ch: make(chan struct{}, 1)}
		lm.waiters[ks] = append(lm.waiters[ks], w)
		lm.waitsFor[tx.ID] = ks
		lm.mu.Unlock()

		timer := time.NewTimer(lm.timeout)
		defer timer.Stop()
		select {
		case <-w.ch:
			// Granted by the releaser. Ownership in lm.locks was set by the
			// releaser; record the acquisition on the tx.
			tx.noteLockAcq(ks)
			return nil
		case <-timer.C:
			lm.removeWaiter(ks, w)
			return dbErr(ErrLockTimeout, "等待行锁 %s 超时 (%s); 持有者未在规定时间内释放", ks, lm.timeout)
		case <-ctx.Done():
			lm.removeWaiter(ks, w)
			return dbErr(ErrLockTimeout, "等待行锁 %s 被取消: %v", ks, ctx.Err())
		}
	}
	// Free lock.
	lm.locks[ks] = &lockHolder{ownerTx: tx.ID, count: 1}
	tx.noteLockAcq(ks)
	lm.mu.Unlock()
	return nil
}

// wouldCycleLocked follows the current wait-for edges starting at holder.
// A cycle containing newcomer is present if holder's wait chain reaches txID.
func (lm *LockManager) wouldCycleLocked(newTx, holderTx int64) bool {
	cur := holderTx
	seen := make(map[int64]bool)
	for cur != 0 && !seen[cur] {
		seen[cur] = true
		if cur == newTx {
			return true
		}
		key, ok := lm.waitsFor[cur]
		if !ok {
			return false
		}
		h, ok := lm.locks[key]
		if !ok {
			return false
		}
		cur = h.ownerTx
	}
	return false
}

func (lm *LockManager) removeWaiter(ks string, w *lockWaiter) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	q := lm.waiters[ks]
	for i, x := range q {
		if x == w {
			lm.waiters[ks] = append(q[:i], q[i+1:]...)
			break
		}
	}
	if len(lm.waiters[ks]) == 0 {
		delete(lm.waiters, ks)
	}
	if lm.waitsFor[w.txID] == ks {
		delete(lm.waitsFor, w.txID)
	}
}

// releaseOne decrements the reentrant count of tx's hold on ks; when the last
// acquisition is released the global lock is handed to the next FIFO waiter.
// Returns true if the lock fully released.
func (lm *LockManager) releaseOne(ownerTx int64, ks string) bool {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	h, ok := lm.locks[ks]
	if !ok || h.ownerTx != ownerTx {
		return false
	}
	h.count--
	if h.count > 0 {
		return false
	}
	delete(lm.locks, ks)
	lm.wakeNextLocked(ks)
	return true
}

// releaseAllForTx releases every lock currently owned by tx (commit/rollback).
func (lm *LockManager) releaseAllForTx(txID int64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	for ks, h := range lm.locks {
		if h.ownerTx == txID {
			delete(lm.locks, ks)
			lm.wakeNextLocked(ks)
		}
	}
	// Any lingering wait entries for this tx are removed (should normally be
	// empty because statements are serialized and waits return).
	delete(lm.waitsFor, txID)
}

// wakeNextLocked hands the lock to the head waiter and signals it.
func (lm *LockManager) wakeNextLocked(ks string) {
	q := lm.waiters[ks]
	for len(q) > 0 {
		w := q[0]
		q = q[1:]
		if len(q) == 0 {
			delete(lm.waiters, ks)
		} else {
			lm.waiters[ks] = q
		}
		// The waiter may have timed out and removed itself; guard with the
		// waitsFor map / channel state. If it is still waiting, grant.
		if cur, ok := lm.waitsFor[w.txID]; ok && cur == ks {
			lm.locks[ks] = &lockHolder{ownerTx: w.txID, count: 1}
			delete(lm.waitsFor, w.txID)
			select {
			case w.ch <- struct{}{}:
			default:
			}
			return
		}
		// stale waiter: skip and try next
	}
}

// WaitEdge is one edge waiter -> holder in the wait-for graph.
type WaitEdge struct {
	WaiterTx   int64  `json:"waiter_tx"`
	WaiterSess string `json:"waiter_session"`
	HolderTx   int64  `json:"holder_tx"`
	HolderSess string `json:"holder_session"`
	Resource   string `json:"resource"`
	Table      string `json:"table"`
	RowID      int64  `json:"row_id"`
}

// HeldLock is a lock held by a session for the UI.
type HeldLock struct {
	Resource string `json:"resource"`
	Table    string `json:"table"`
	RowID    int64  `json:"row_id"`
	Mode     string `json:"mode"`
	Count    int    `json:"count"`
	// AfterSavepointDepth is the savepoint stack depth at/before which the
	// acquisition happened; the lock is released by ROLLBACK TO any
	// savepoint whose LockLen watermark is before this acquisition.
	AcqIndex int `json:"acq_index"`
	// SinceSavepoint is a human-readable label: the latest savepoint after
	// which this lock was acquired.
	SinceSavepoint string `json:"since_savepoint"`
}

// Snapshot builds the current wait-for edges. Session id resolution is done
// by the engine to avoid lock ordering issues.
func (lm *LockManager) snapshotEdges(resolve func(txID int64) string) []WaitEdge {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	var edges []WaitEdge
	for waiterTx, ks := range lm.waitsFor {
		h, ok := lm.locks[ks]
		if !ok {
			continue
		}
		lk := parseLockKey(ks)
		edges = append(edges, WaitEdge{
			WaiterTx:   waiterTx,
			WaiterSess: resolve(waiterTx),
			HolderTx:   h.ownerTx,
			HolderSess: resolve(h.ownerTx),
			Resource:   ks,
			Table:      lk.Table,
			RowID:      lk.RowID,
		})
	}
	return edges
}

func parseLockKey(s string) LockKey {
	// key format is table + ":" + rowid; table names are identifiers without
	// colons in this dialect.
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ':' {
			id := int64(0)
			for _, c := range s[i+1:] {
				id = id*10 + int64(c-'0')
			}
			return LockKey{Table: s[:i], RowID: id}
		}
	}
	return LockKey{Table: s}
}

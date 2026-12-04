package engine

import (
	"sync/atomic"
)

const (
	txStateActive     int32 = 0
	txStateCommitted  int32 = 1
	txStateRolledBack int32 = 2
)

// Savepoint is a stack marker. The two lengths are watermarks into the tx's
// undo log and lock-acquisition log. Establishing a savepoint is O(1): it only
// appends a frame. ROLLBACK TO truncates logs back to the marker and reslices
// the frame stack; cost is proportional only to the work being undone, never to
// the total number of savepoints ever created.
type Savepoint struct {
	Name    string `json:"name"`
	Depth   int    `json:"depth"` // 1-based stack depth at creation
	UndoLen int    `json:"undo_len"`
	LockLen int    `json:"lock_len"`
}

type LockAcq struct {
	Key string `json:"key"`
}

// undoKind identifies what an undo entry reverses.
type undoKind int

const (
	undoInsertRow undoKind = iota
	undoUpdateRow
	undoDeleteRow
	undoCreateTable
	undoDropTable
	undoCreateIndex
	undoDropIndex
)

type undoEntry struct {
	kind  undoKind
	table *Table
	rowID int64
	prev  *RowVersion // head before update/delete, or tombstone head before a reuse-insert
	newV  *RowVersion // version applied by insert/update/delete
	index *Index      // for index DDL
}

// Tx is one transaction (session-local). All fields are accessed under the
// owning Session's serialization mutex except tx.state (atomic) and the lock
// manager's own structures.
type Tx struct {
	ID   int64
	Sess *Session

	state atomic.Int32

	undo     []*undoEntry
	sps      []*Savepoint
	spIndex  map[string]int // name -> topmost frame index (validated on use; stale after truncation)
	lockAcqs []LockAcq
	lockCnt  map[string]int

	cursors map[string]*Cursor
}

func newTx(id int64, s *Session) *Tx {
	t := &Tx{
		ID:      id,
		Sess:    s,
		lockCnt: make(map[string]int),
		spIndex: make(map[string]int),
		cursors: make(map[string]*Cursor),
	}
	t.state.Store(txStateActive)
	return t
}

func (t *Tx) committed() bool { return t.state.Load() == txStateCommitted }

func (t *Tx) noteLockAcq(key string) {
	t.lockCnt[key]++
	t.lockAcqs = append(t.lockAcqs, LockAcq{Key: key})
}

// savepoint pushes a frame. Duplicate names are allowed and resolve to the
// topmost frame with that name.
func (t *Tx) savepoint(name string) *Savepoint {
	sp := &Savepoint{
		Name:    name,
		Depth:   len(t.sps) + 1,
		UndoLen: len(t.undo),
		LockLen: len(t.lockAcqs),
	}
	t.sps = append(t.sps, sp)
	t.spIndex[name] = len(t.sps) - 1
	return sp
}

// findSavepoint returns the topmost frame named name and its stack index.
// A name->index map gives O(1) lookup for the common unique-name case; the map
// may hold stale indices after stack truncation, so the entry is validated and
// a reverse scan is used as the fallback (also correctly handles duplicate
// names where the mapped top frame was popped).
func (t *Tx) findSavepoint(name string) (*Savepoint, int) {
	if idx, ok := t.spIndex[name]; ok && idx >= 0 && idx < len(t.sps) && t.sps[idx].Name == name {
		return t.sps[idx], idx
	}
	for i := len(t.sps) - 1; i >= 0; i-- {
		if t.sps[i].Name == name {
			return t.sps[i], i
		}
	}
	return nil, -1
}

// rollbackTo undoes everything after the named savepoint, releases locks
// acquired after its watermark, and destroys frames above it. The named
// savepoint itself stays active (PostgreSQL-style: it can be rolled back to
// repeatedly).
func (t *Tx) rollbackTo(e *Engine, name string) error {
	sp, idx := t.findSavepoint(name)
	if sp == nil {
		return dbErr(ErrSavepointNotFound, "保存点 %q 不存在; 当前保存点栈: %s", name, t.savepointNames())
	}
	t.undoTo(e, sp.UndoLen)
	t.releaseLocksTo(e, sp.LockLen)
	// Drop frames above the target; keep the target frame itself.
	t.sps = t.sps[:idx+1]
	return nil
}

// releaseSavepoint removes the named frame and all frames above it. Its
// changes remain in the transaction and are covered by the parent frame's
// watermark, so rolling back the parent undoes them together.
func (t *Tx) releaseSavepoint(name string) error {
	_, idx := t.findSavepoint(name)
	if idx < 0 {
		return dbErr(ErrSavepointNotFound, "保存点 %q 不存在; 当前保存点栈: %s", name, t.savepointNames())
	}
	t.sps = t.sps[:idx]
	return nil
}

func (t *Tx) savepointNames() string {
	if len(t.sps) == 0 {
		return "(空)"
	}
	out := ""
	for i, sp := range t.sps {
		if i > 0 {
			out += " > "
		}
		out += sp.Name
	}
	return out
}

// undoTo reverses undo entries [targetLen, len(undo)) in reverse order.
func (t *Tx) undoTo(e *Engine, targetLen int) {
	for i := len(t.undo) - 1; i >= targetLen; i-- {
		t.undo[i].applyUndo(e)
	}
	t.undo = t.undo[:targetLen]
}

// releaseLocksTo releases lock acquisitions recorded at index >= mark. Each
// acquisition record corresponds to one LockManager reentrant acquisition, so
// each popped record decrements both the tx-side count and the LM holder count;
// the global row lock is handed to waiters only when the last acquisition of
// that key unwinds.
func (t *Tx) releaseLocksTo(e *Engine, mark int) {
	if mark >= len(t.lockAcqs) {
		return
	}
	for i := len(t.lockAcqs) - 1; i >= mark; i-- {
		key := t.lockAcqs[i].Key
		t.lockCnt[key]--
		if t.lockCnt[key] <= 0 {
			delete(t.lockCnt, key)
		}
		e.lm.releaseOne(t.ID, key)
	}
	t.lockAcqs = t.lockAcqs[:mark]
}

// rollbackAll reverses every change and releases every lock/cursor.
func (t *Tx) rollbackAll(e *Engine) {
	t.undoTo(e, 0)
	e.lm.releaseAllForTx(t.ID)
	for _, c := range t.cursors {
		c.markClosed()
		e.unregisterCursor(c)
	}
	t.cursors = make(map[string]*Cursor)
	t.state.Store(txStateRolledBack)
}

// commitFinalize marks the tx committed, finalizes dirty counters, releases
// all locks and moves WITH HOLD cursors to the session. Cursors without HOLD
// are closed.
func (t *Tx) commitFinalize(e *Engine, s *Session) {
	// Versions are already in shared storage; make them visible.
	t.state.Store(txStateCommitted)
	// All row-change undo entries are now finalized: clear the dirty gate.
	for _, u := range t.undo {
		if u.table != nil && isRowUndo(u.kind) {
			u.table.mu.Lock()
			u.table.uncommittedWrites--
			u.table.mu.Unlock()
		}
	}
	e.lm.releaseAllForTx(t.ID)
	for name, c := range t.cursors {
		if c.Hold {
			c.OwnerTx = t
			s.holds[name] = c
		} else {
			c.markClosed()
			e.unregisterCursor(c)
		}
	}
	t.cursors = make(map[string]*Cursor)
}

func isRowUndo(k undoKind) bool {
	return k == undoInsertRow || k == undoUpdateRow || k == undoDeleteRow
}

func (u *undoEntry) applyUndo(e *Engine) {
	switch u.kind {
	case undoInsertRow:
		t := u.table
		t.mu.Lock()
		t.indexRemoveRow(u.rowID, u.newV.Data)
		if u.prev != nil {
			// The insert reused a deleted rowid chain: restore the previous
			// head (the delete tombstone) instead of dropping the chain.
			if ch := t.rows[u.rowID]; ch != nil {
				ch.Head = u.prev
			}
		} else {
			delete(t.rows, u.rowID)
		}
		t.uncommittedWrites--
		t.mu.Unlock()
	case undoUpdateRow:
		t := u.table
		t.mu.Lock()
		// Reverse the index swap: new head keys -> previous head keys.
		t.indexSwap(u.rowID, u.newV.Data, u.prev.Data)
		if ch := t.rows[u.rowID]; ch != nil {
			ch.Head = u.prev
		}
		t.uncommittedWrites--
		t.mu.Unlock()
	case undoDeleteRow:
		t := u.table
		t.mu.Lock()
		// The delete had removed the old keys; restore them.
		t.indexAddRow(u.rowID, u.prev.Data)
		if ch := t.rows[u.rowID]; ch != nil {
			ch.Head = u.prev
		}
		t.uncommittedWrites--
		t.mu.Unlock()
	case undoCreateTable:
		e.mu.Lock()
		delete(e.tables, u.table.Name)
		e.mu.Unlock()
	case undoDropTable:
		e.mu.Lock()
		e.tables[u.table.Name] = u.table
		e.mu.Unlock()
	case undoCreateIndex:
		t := u.table
		t.mu.Lock()
		delete(t.indexes, u.index.Name)
		for i, ix := range t.indexOrder {
			if ix == u.index {
				t.indexOrder = append(t.indexOrder[:i], t.indexOrder[i+1:]...)
				break
			}
		}
		t.mu.Unlock()
	case undoDropIndex:
		t := u.table
		t.mu.Lock()
		t.indexes[u.index.Name] = u.index
		t.indexOrder = append(t.indexOrder, u.index)
		t.mu.Unlock()
	}
}

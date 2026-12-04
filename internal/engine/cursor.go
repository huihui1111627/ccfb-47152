package engine

import (
	"context"
	"fmt"
)

// Cursor is a scrollable cursor over an ordered list of rowids captured at
// OPEN. The sequence (order + membership ids) is fixed at OPEN; each FETCH
// reads the current visible values of the target rowid live. This gives the
// required "other statements in the same tx may change/delete the current
// row" behavior with explicit errors.
type Cursor struct {
	SessionID string
	Name      string
	Stmt      *SelectStmt

	TableName string
	Table     *Table

	Hold      bool // WITH HOLD: survives COMMIT, closed by ROLLBACK
	ForUpdate bool // locks the destination row on every row FETCH
	Scroll    bool

	Open   bool
	RowIDs []int64
	Pos    int // -1 before first, n after last
	Status NavStatus

	LastRowID  int64
	LastValues []any
	Columns    []ColInfo
	OwnerTx    *Tx
	LastNav    NavResult
}

func (c *Cursor) markClosed() {
	c.Open = false
	c.Status = NavClosed
}

// CursorInfo is the JSON/state view of a cursor.
type CursorInfo struct {
	Name        string    `json:"name"`
	State       string    `json:"state"` // declared | open | closed
	Hold        bool      `json:"hold"`
	ForUpdate   bool      `json:"for_update"`
	Scroll      bool      `json:"scroll"`
	Position    int       `json:"position"` // 0-based index (-1 before, n after)
	RowNumber   int       `json:"row_number"`
	Total       int       `json:"total"`
	Status      string    `json:"status"`
	RowID       int64     `json:"row_id,omitempty"`
	Columns     []ColInfo `json:"columns,omitempty"`
	CurrentRow  []any     `json:"current_row,omitempty"`
	Query       string    `json:"query,omitempty"`
	LastMessage string    `json:"last_message,omitempty"`
}

// info builds the JSON/state view of a cursor. viewer is the transaction whose
// read view is used to resolve the current row live; callers pass the session's
// current transaction (or nil in autocommit after a HOLD cursor survived
// commit). Using the cursor's opening transaction here would show stale
// versions after COMMIT + a new transaction.
func (c *Cursor) info(e *Engine, viewer *Tx) *CursorInfo {
	state := "declared"
	if c.Open {
		state = "open"
	} else if c.Status == NavClosed {
		state = "closed"
	}
	ci := &CursorInfo{
		Name:      c.Name,
		State:     state,
		Hold:      c.Hold,
		ForUpdate: c.ForUpdate,
		Scroll:    c.Scroll,
		Position:  c.Pos,
		RowNumber: CursorRowNumber(c.Pos, len(c.RowIDs)),
		Total:     len(c.RowIDs),
		Status:    string(c.Status),
		Columns:   c.Columns,
		Query:     c.QuerySQL(),
	}
	if c.Open && c.Pos >= 0 && c.Pos < len(c.RowIDs) {
		rid := c.RowIDs[c.Pos]
		ci.RowID = rid
		if c.Table != nil {
			c.Table.mu.RLock()
			ch := c.Table.rows[rid]
			var data []any
			var gone bool
			if ch == nil {
				gone = true
			} else {
				v := ch.visibleVersion(viewer)
				if v == nil || v.Deleted {
					gone = true
				} else {
					data = v.Data
				}
			}
			c.Table.mu.RUnlock()
			if gone {
				ci.Status = string(NavRowGone)
			} else if len(c.Columns) > 0 {
				if vals, err := projectRowForTable(c.Table, c.Stmt, data); err == nil {
					ci.CurrentRow = vals
				} else {
					ci.CurrentRow = data
				}
			} else {
				ci.CurrentRow = data
			}
		}
	}
	return ci
}

// QuerySQL reconstructs a readable rendering of the cursor query for the UI.
func (c *Cursor) QuerySQL() string {
	if c.Stmt == nil {
		return ""
	}
	return renderSelect(c.Stmt)
}

// findCursor locates a cursor in the session's active tx or among hold cursors.
// The returned tx is the registry owning the cursor (may be a committed tx for
// WITH HOLD cursors).
func (s *Session) findCursor(name string) (*Cursor, *Tx, bool) {
	if s.tx != nil {
		if c, ok := s.tx.cursors[name]; ok {
			return c, s.tx, true
		}
	}
	if c, ok := s.holds[name]; ok {
		return c, c.OwnerTx, true
	}
	return nil, nil, false
}

func (e *Engine) execDeclare(ctx context.Context, tx *Tx, s *Session, d *DeclareStmt) *Result {
	if _, _, exists := s.findCursor(d.Name); exists {
		return errResult(dbErr(ErrCursorAlreadyOpen, "游标 %q 已存在 (请先 CLOSE)", d.Name))
	}
	if d.Hold && d.Select.ForUpdate {
		return errResult(dbErr(ErrHoldForUpdate, "WITH HOLD 游标不能同时声明 FOR UPDATE: 提交后行锁已释放, 保留游标不能继续加锁"))
	}
	t, err := e.tableLookup(d.Select.Table)
	if err != nil {
		return errResult(err)
	}
	cols, err := outputColumns(t, d.Select)
	if err != nil {
		return errResult(err)
	}
	c := &Cursor{
		SessionID: s.ID,
		Name:      d.Name,
		Stmt:      d.Select,
		TableName: t.Name,
		Table:     t,
		Hold:      d.Hold,
		ForUpdate: d.Select.ForUpdate,
		Scroll:    d.Scroll,
		Pos:       -1,
		Status:    "declared",
		Columns:   cols,
		OwnerTx:   tx,
	}
	tx.cursors[d.Name] = c
	e.registerCursor(c)
	return &Result{OK: true, Message: fmt.Sprintf("游标 %q 已声明 (%s%s), 执行 OPEN %s 打开", d.Name,
		ternary(d.Hold, "WITH HOLD", "WITHOUT HOLD"), ternary(d.Select.ForUpdate, " FOR UPDATE", " 只读"), d.Name)}
}

func (e *Engine) execOpen(ctx context.Context, tx *Tx, s *Session, o *OpenStmt) *Result {
	c, _, ok := s.findCursor(o.Name)
	if !ok {
		return errResult(dbErr(ErrCursorNotFound, "游标 %q 不存在, 请先 DECLARE", o.Name))
	}
	if c.Open {
		return errResult(dbErr(ErrCursorAlreadyOpen, "游标 %q 已经打开", o.Name))
	}
	qr, err := e.executeQuery(tx, c.Stmt)
	if err != nil {
		return errResult(err)
	}
	c.Table = qr.Table
	c.RowIDs = make([]int64, len(qr.Entries))
	for i, en := range qr.Entries {
		c.RowIDs[i] = en.RID
	}
	c.Open = true
	c.Pos = -1
	c.Status = NavBeforeFirst
	c.LastNav = Navigate(len(c.RowIDs), -1, DirNext, 0) // OPEN 等价于停在首行之前
	res := &Result{OK: true, Cursor: c.info(e, tx), IndexUsed: qr.IndexUsed,
		Message: fmt.Sprintf("游标 %q 已打开, 结果 %d 行, 当前位于第一行之前 (0/%d); FETCH NEXT 取第一行", c.Name, len(c.RowIDs), len(c.RowIDs))}
	res.Cursor.LastMessage = res.Message
	return res
}

// execFetch handles FETCH and MOVE. wantRow=false for MOVE (navigation only).
func (e *Engine) execFetch(ctx context.Context, tx *Tx, s *Session, f *FetchStmt, wantRow bool) *Result {
	c, regTx, ok := s.findCursor(f.Name)
	if !ok {
		return errResult(dbErr(ErrCursorNotFound, "游标 %q 不存在", f.Name))
	}
	if !c.Open {
		return errResult(dbErr(ErrCursorNotOpen, "游标 %q 尚未 OPEN", f.Name))
	}
	n := len(c.RowIDs)
	nav := Navigate(n, c.Pos, f.Dir, f.N)
	c.Pos = nav.Pos
	c.LastNav = nav

	res := &Result{OK: true, Cursor: &CursorInfo{Name: c.Name, Total: n, Position: c.Pos, RowNumber: CursorRowNumber(c.Pos, n)}}

	if nav.Status == NavBeforeFirst || nav.Status == NavAfterLast {
		c.Status = nav.Status
		msg := BoundaryMessage(nav.Status, c.Pos, n)
		res.Message = msg
		res.Cursor = c.info(e, tx)
		res.Cursor.LastMessage = msg
		return res
	}

	rid := c.RowIDs[nav.Pos]
	// Resolve the target row under a short read lock, then release before any
	// lock acquisition to avoid lock-order inversion with table writers.
	c.Table.mu.RLock()
	ch := c.Table.rows[rid]
	var data []any
	gone := false
	if ch == nil {
		gone = true
	} else {
		v := ch.visibleVersion(tx)
		if v == nil || v.Deleted {
			gone = true
		} else {
			data = v.Data
		}
	}
	c.Table.mu.RUnlock()

	if gone {
		c.Status = NavRowGone
		msg := BoundaryMessage(NavRowGone, c.Pos, n)
		res.Message = msg
		res.Cursor = c.info(e, tx)
		res.Cursor.LastMessage = msg
		return res
	}

	// FOR UPDATE: lock exactly the destination row ("读到哪一行锁住哪一行").
	// Locks are transaction-scoped; CLOSE does not release them.
	if c.ForUpdate {
		lockTx := tx
		if regTx != nil && regTx.state.Load() == txStateCommitted {
			// HOLD+FOR UPDATE is rejected at DECLARE, so this cannot happen;
			// keep the guard explicit.
			return errResult(dbErr(ErrHoldForUpdate, "已提交的 HOLD 游标不能加行锁"))
		}
		if err := e.lm.Acquire(ctx, lockTx, LockKey{Table: c.TableName, RowID: rid}); err != nil {
			return errResult(err)
		}
	}

	c.Status = NavRow
	c.LastRowID = rid
	c.LastValues = data

	if wantRow {
		vals, err := projectRowForTable(c.Table, c.Stmt, data)
		if err != nil {
			return errResult(err)
		}
		res.Columns = c.Columns
		res.Rows = [][]any{vals}
		res.Message = fmt.Sprintf("游标 %q 第 %d/%d 行 (rowid=%d)", c.Name, c.Pos+1, n, rid)
	} else {
		res.Message = fmt.Sprintf("MOVE 游标 %q 到第 %d/%d 行 (rowid=%d)", c.Name, c.Pos+1, n, rid)
	}
	res.Cursor = c.info(e, tx)
	res.Cursor.LastMessage = res.Message
	return res
}

func (e *Engine) execClose(ctx context.Context, tx *Tx, s *Session, cl *CloseStmt) *Result {
	c, _, ok := s.findCursor(cl.Name)
	if !ok {
		return errResult(dbErr(ErrCursorNotFound, "游标 %q 不存在", cl.Name))
	}
	c.markClosed()
	e.unregisterCursor(c)
	if s.tx != nil {
		delete(s.tx.cursors, cl.Name)
	}
	delete(s.holds, cl.Name)
	// Note: row locks acquired by a FOR UPDATE cursor are NOT released here;
	// they belong to the transaction and unwind at COMMIT/ROLLBACK or at a
	// ROLLBACK TO savepoint preceding the acquisition.
	return &Result{OK: true, Message: fmt.Sprintf("游标 %q 已关闭 (其持有的行锁按事务规则保留, 直到提交/回滚或回退到更早的保存点)", cl.Name)}
}

// resolveCurrentOf validates the cursor's current row for
// UPDATE/DELETE ... WHERE CURRENT OF. It returns the rowid.
func (e *Engine) resolveCurrentOf(s *Session, tx *Tx, cursorName, tableName string) (*Cursor, int64, error) {
	c, _, ok := s.findCursor(cursorName)
	if !ok {
		return nil, 0, dbErr(ErrCursorNotFound, "游标 %q 不存在", cursorName)
	}
	if !c.Open {
		return nil, 0, dbErr(ErrCursorNotOpen, "游标 %q 尚未 OPEN, 不能使用 WHERE CURRENT OF", cursorName)
	}
	if c.TableName != tableName {
		return nil, 0, dbErr(ErrUnknownTable, "游标 %q 基于表 %q, 不能对表 %q 使用 CURRENT OF", cursorName, c.TableName, tableName)
	}
	if c.Pos < 0 || c.Pos >= len(c.RowIDs) || c.Status != NavRow {
		return nil, 0, dbErr(ErrCursorNotOpen, "游标 %q 当前停在边界 (%s, 位置 %d/%d), 没有可修改的当前行",
			cursorName, c.Status, c.Pos+1, len(c.RowIDs))
	}
	rid := c.RowIDs[c.Pos]
	t := c.Table
	t.mu.RLock()
	ch := t.rows[rid]
	var data []any
	if ch != nil {
		v := ch.visibleVersion(tx)
		if v != nil && !v.Deleted {
			data = v.Data
		}
	}
	t.mu.RUnlock()
	if data == nil {
		return nil, 0, dbErr(ErrCursorRowDeleted, "游标 %q 的当前行 (rowid=%d) 已被本事务的其他语句删除或不可见, 不能再对它执行 CURRENT OF 修改/删除", cursorName, rid)
	}
	if c.Stmt.Where != nil {
		resolve := func(name string) int {
			idx, _, ok := t.columnIndex(name)
			if ok {
				return idx
			}
			return -1
		}
		okMatch, err := evalWhereWith(c.Stmt.Where, data, resolve)
		if err != nil {
			return nil, 0, err
		}
		if !okMatch {
			return nil, 0, dbErr(ErrCursorRowNoLongerMatches, "游标 %q 的当前行 (rowid=%d) 已被修改, 不再满足游标查询条件, 不能执行 CURRENT OF 修改/删除", cursorName, rid)
		}
	}
	return c, rid, nil
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

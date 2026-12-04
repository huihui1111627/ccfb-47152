package engine

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Result is the unified outcome of one SQL statement.
type Result struct {
	OK        bool        `json:"ok"`
	Code      string      `json:"code,omitempty"`
	Error     string      `json:"error,omitempty"`
	Message   string      `json:"message,omitempty"`
	Columns   []ColInfo   `json:"columns,omitempty"`
	Rows      [][]any     `json:"rows,omitempty"`
	Affected  int64       `json:"affected,omitempty"`
	Cursor    *CursorInfo `json:"cursor,omitempty"`
	IndexUsed string      `json:"index_used,omitempty"`
	ElapsedNs int64       `json:"elapsed_ns,omitempty"`
	SQL       string      `json:"sql,omitempty"`
}

func okResult(msg string) *Result {
	return &Result{OK: true, Message: msg}
}

func errResult(err error) *Result {
	de := asDBError(err)
	return &Result{OK: false, Code: de.Code, Error: de.Msg}
}

// ColInfo describes an output column.
type ColInfo struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
}

// SessionState is the full UI-facing snapshot of one session.
type SessionState struct {
	ID          string        `json:"id"`
	Busy        bool          `json:"busy"`
	InTx        bool          `json:"in_tx"`
	TxID        int64         `json:"tx_id"`
	LastSQL     string        `json:"last_sql,omitempty"`
	CreatedAt   time.Time     `json:"created_at"`
	Savepoints  []Savepoint   `json:"savepoints"`
	Locks       []HeldLock    `json:"locks"`
	Cursors     []*CursorInfo `json:"cursors"`
	HoldCursors int           `json:"hold_cursors"`
}

// GraphResponse is the lock wait-for graph plus all session states.
type GraphResponse struct {
	Sessions []*SessionState `json:"sessions"`
	Edges    []WaitEdge      `json:"edges"`
}

// TableInfo / IndexInfo power the catalog panel.
type TableInfo struct {
	Name    string       `json:"name"`
	Columns []ColumnInfo `json:"columns"`
	Indexes []IndexInfo  `json:"indexes"`
	Rows    int64        `json:"rows"`
}

type ColumnInfo struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	PK         bool   `json:"pk"`
	NotNull    bool   `json:"not_null"`
	Unique     bool   `json:"unique"`
	HasDefault bool   `json:"has_default"`
}

type IndexInfo struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Unique  bool     `json:"unique"`
	Keys    int      `json:"keys"`
}

// Engine is the whole database instance: catalog, sessions, lock manager and
// the engine-wide open-cursor registry.
type Engine struct {
	mu       sync.RWMutex // protects tables / sessions / txSess maps
	tables   map[string]*Table
	sessions map[string]*Session
	txSess   map[int64]*Session

	curMu     sync.RWMutex
	cursorReg map[string]*Cursor // sessionID + "\x00" + cursorName

	lm *LockManager

	nextSessID atomic.Int64
	nextTxID   atomic.Int64

	lockTimeout time.Duration
	StartedAt   time.Time
}

type Option func(*Engine)

func WithLockTimeout(d time.Duration) Option {
	return func(e *Engine) { e.lockTimeout = d }
}

func NewEngine(opts ...Option) *Engine {
	e := &Engine{
		tables:      make(map[string]*Table),
		sessions:    make(map[string]*Session),
		txSess:      make(map[int64]*Session),
		cursorReg:   make(map[string]*Cursor),
		lockTimeout: 30 * time.Second,
		StartedAt:   time.Now(),
	}
	for _, o := range opts {
		o(e)
	}
	e.lm = NewLockManager(e.lockTimeout)
	return e
}

func (e *Engine) LockManager() *LockManager { return e.lm }

// Session is one client connection-like window. All statements on a session are
// serialized by s.mu; State uses TryLock so the UI can still poll while a
// statement is blocked waiting for a lock (the cached state is returned).
type Session struct {
	ID        string
	eng       *Engine
	mu        sync.Mutex
	tx        *Tx
	holds     map[string]*Cursor
	LastSQL   string
	CreatedAt time.Time
	cache     atomic.Pointer[SessionState]
}

func (e *Engine) CreateSession() *Session {
	id := fmt.Sprintf("s%d", e.nextSessID.Add(1))
	s := &Session{
		ID:        id,
		eng:       e,
		holds:     make(map[string]*Cursor),
		CreatedAt: time.Now(),
	}
	e.mu.Lock()
	e.sessions[id] = s
	e.mu.Unlock()
	return s
}

func (e *Engine) GetSession(id string) (*Session, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	s, ok := e.sessions[id]
	return s, ok
}

func (e *Engine) CloseSession(id string) bool {
	e.mu.Lock()
	s, ok := e.sessions[id]
	if ok {
		delete(e.sessions, id)
	}
	e.mu.Unlock()
	if !ok {
		return false
	}
	s.mu.Lock()
	if s.tx != nil {
		e.rollbackTx(s, s.tx)
	}
	for _, c := range s.holds {
		c.markClosed()
		e.unregisterCursor(c)
	}
	s.holds = make(map[string]*Cursor)
	s.mu.Unlock()
	return true
}

func (e *Engine) newTx(s *Session) *Tx {
	tx := newTx(e.nextTxID.Add(1), s)
	e.mu.Lock()
	e.txSess[tx.ID] = s
	e.mu.Unlock()
	return tx
}

func (e *Engine) unregisterTx(tx *Tx) {
	e.mu.Lock()
	delete(e.txSess, tx.ID)
	e.mu.Unlock()
}

func cursorRegKey(sessID, name string) string { return sessID + "\x00" + name }

func (e *Engine) registerCursor(c *Cursor) {
	e.curMu.Lock()
	e.cursorReg[cursorRegKey(c.SessionID, c.Name)] = c
	e.curMu.Unlock()
}

func (e *Engine) unregisterCursor(c *Cursor) {
	e.curMu.Lock()
	delete(e.cursorReg, cursorRegKey(c.SessionID, c.Name))
	e.curMu.Unlock()
}

// ExecSQL parses and executes one SQL text (may contain several statements;
// they run sequentially in the session). It never panics on SQL errors.
func (e *Engine) ExecSQL(ctx context.Context, s *Session, sql string) *Result {
	start := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastSQL = sql

	stmts, perr := Parse(sql)
	if perr != nil {
		r := errResult(perr)
		r.SQL = sql
		r.ElapsedNs = time.Since(start).Nanoseconds()
		return r
	}
	var last *Result
	for _, st := range stmts {
		last = e.execOne(ctx, s, st)
		if !last.OK {
			break
		}
	}
	if last == nil {
		last = okResult("")
	}
	last.SQL = sql
	last.ElapsedNs = time.Since(start).Nanoseconds()
	return last
}

// execOne runs a single AST statement, managing the session transaction and
// statement-level atomicity (a failed statement undoes only its own changes).
// The caller holds s.mu.
func (e *Engine) execOne(ctx context.Context, s *Session, st Stmt) *Result {
	// Transaction control that does not need an ambient tx.
	switch st.(type) {
	case *BeginStmt:
		if s.tx != nil {
			return &Result{OK: true, Message: fmt.Sprintf("会话 %s 已在事务 #%d 中, BEGIN 忽略", s.ID, s.tx.ID)}
		}
		s.tx = e.newTx(s)
		return &Result{OK: true, Message: fmt.Sprintf("会话 %s 开启事务 #%d (自动提交已关闭, 直到 COMMIT/ROLLBACK)", s.ID, s.tx.ID)}
	case *CommitStmt:
		if s.tx == nil {
			return okResult("当前处于自动提交模式, 没有活动事务; COMMIT 为空操作")
		}
		tx := s.tx
		e.commitTx(s, tx)
		s.tx = nil
		return okResult(fmt.Sprintf("事务 #%d 已提交: 修改生效, 行锁全部释放, 非 HOLD 游标关闭, WITH HOLD 游标保留", tx.ID))
	case *RollbackStmt:
		rb := st.(*RollbackStmt)
		if rb.ToSavepoint == "" {
			if s.tx == nil {
				return okResult("当前处于自动提交模式, 没有活动事务; ROLLBACK 为空操作")
			}
			tx := s.tx
			e.rollbackTx(s, tx)
			s.tx = nil
			return okResult(fmt.Sprintf("事务 #%d 已整体回滚: 所有修改撤销, 所有锁释放, 所有游标(含 WITH HOLD)关闭", tx.ID))
		}
		// ROLLBACK TO requires an ambient tx; implicitly start one so the
		// error is reported against an empty stack instead of crashing.
		if s.tx == nil {
			s.tx = e.newTx(s)
		}
		tx := s.tx
		markU, markL := len(tx.undo), len(tx.lockAcqs)
		if err := tx.rollbackTo(e, rb.ToSavepoint); err != nil {
			tx.undoTo(e, markU)
			tx.releaseLocksTo(e, markL)
			return errResult(err)
		}
		return okResult(fmt.Sprintf("已回退到保存点 %q: 其后的修改全部撤销, 其后取得的行锁全部释放; 该保存点本身保留, 可再次回退", rb.ToSavepoint))
	}

	// Statements that establish a durable session tx when run in autocommit.
	implicitTx := false
	transient := false
	tx := s.tx
	switch st.(type) {
	case *SavepointStmt, *ReleaseStmt, *DeclareStmt:
		if tx == nil {
			tx = e.newTx(s)
			s.tx = tx
			implicitTx = true
		}
	default:
		if tx == nil {
			tx = e.newTx(s)
			transient = true
		}
	}

	markU, markL := len(tx.undo), len(tx.lockAcqs)
	res := e.dispatch(ctx, s, tx, st)
	if !res.OK {
		// Statement atomicity: undo partial effects and release locks this
		// statement acquired. User savepoint frames are untouched because
		// their watermarks are <= the pre-statement lengths.
		tx.undoTo(e, markU)
		tx.releaseLocksTo(e, markL)
		if transient {
			e.rollbackTransient(s, tx)
		}
		return res
	}
	if transient {
		e.commitTransient(s, tx)
	}
	_ = implicitTx
	return res
}

// commitTx finalizes an explicit session transaction.
func (e *Engine) commitTx(s *Session, tx *Tx) {
	tx.commitFinalize(e, s)
	e.unregisterTx(tx)
}

// rollbackTx aborts an explicit session transaction.
func (e *Engine) rollbackTx(s *Session, tx *Tx) {
	tx.rollbackAll(e)
	e.lm.releaseAllForTx(tx.ID)
	e.unregisterTx(tx)
}

// commitTransient commits a one-statement autocommit transaction.
func (e *Engine) commitTransient(s *Session, tx *Tx) {
	tx.commitFinalize(e, s)
	e.unregisterTx(tx)
}

// rollbackTransient discards a failed one-statement autocommit transaction.
func (e *Engine) rollbackTransient(s *Session, tx *Tx) {
	tx.rollbackAll(e)
	e.unregisterTx(tx)
}

func (e *Engine) dispatch(ctx context.Context, s *Session, tx *Tx, st Stmt) *Result {
	switch x := st.(type) {
	case *CreateTableStmt:
		return e.execCreateTable(tx, x)
	case *CreateIndexStmt:
		return e.execCreateIndex(tx, x)
	case *DropTableStmt:
		return e.execDropTable(tx, x)
	case *DropIndexStmt:
		return e.execDropIndex(tx, x)
	case *ShowTablesStmt:
		return e.execShowTables()
	case *InsertStmt:
		return e.execInsert(ctx, tx, x)
	case *UpdateStmt:
		return e.execUpdate(ctx, s, tx, x)
	case *DeleteStmt:
		return e.execDelete(ctx, s, tx, x)
	case *SelectStmt:
		return e.execSelect(ctx, tx, x)
	case *SavepointStmt:
		tx.savepoint(x.Name)
		return okResult(fmt.Sprintf("保存点 %q 已建立 (栈深度 %d, undo 水位 %d, 锁水位 %d)", x.Name, len(tx.sps), len(tx.undo), len(tx.lockAcqs)))
	case *ReleaseStmt:
		if err := tx.releaseSavepoint(x.Name); err != nil {
			return errResult(err)
		}
		return okResult(fmt.Sprintf("保存点 %q 已释放; 其中修改并入上一层, 上一层回退时会一起撤销", x.Name))
	case *DeclareStmt:
		return e.execDeclare(ctx, tx, s, x)
	case *OpenStmt:
		return e.execOpen(ctx, tx, s, x)
	case *FetchStmt:
		return e.execFetch(ctx, tx, s, x, true)
	case *MoveStmt:
		return e.execFetch(ctx, tx, s, &FetchStmt{Name: x.Name, Dir: x.Dir, N: x.N}, false)
	case *CloseStmt:
		return e.execClose(ctx, tx, s, x)
	default:
		return errResult(dbErr(ErrUnsupported, "未实现的语句类型 %T", st))
	}
}

// ---------- DDL ----------

func (e *Engine) execCreateTable(tx *Tx, st *CreateTableStmt) *Result {
	name := lowerASCII(st.Name)
	e.mu.Lock()
	if _, exists := e.tables[name]; exists {
		e.mu.Unlock()
		if st.IfNotExists {
			return okResult(fmt.Sprintf("表 %s 已存在, IF NOT EXISTS 跳过", st.Name))
		}
		return errResult(dbErr(ErrTableExists, "表 %q 已存在", st.Name))
	}
	cols := make([]*Column, 0, len(st.Cols))
	seen := map[string]bool{}
	for _, cd := range st.Cols {
		cn := lowerASCII(cd.Name)
		if seen[cn] {
			e.mu.Unlock()
			return errResult(dbErr(ErrParse, "列名重复: %s", cd.Name))
		}
		seen[cn] = true
		cols = append(cols, &Column{
			Name:       cd.Name,
			Type:       cd.Type,
			TypeName:   cd.TypeText,
			PK:         cd.PK,
			NotNull:    cd.NotNull || cd.PK,
			Unique:     cd.Unique,
			Default:    cd.Default,
			HasDefault: cd.HasDefault,
		})
	}
	t := newTable(st.Name, cols)
	e.tables[name] = t
	// Record the table creation before building auto indexes so a failure
	// mid-way is undone by the statement/savepoint rollback.
	tx.undo = append(tx.undo, &undoEntry{kind: undoCreateTable, table: t})
	e.mu.Unlock()

	// Auto indexes for UNIQUE columns and non-integer PRIMARY KEY columns.
	autoIdx := 0
	for i, c := range cols {
		if c.Unique || (c.PK && c.Type != TypeInt) {
			autoIdx++
			iname := fmt.Sprintf("__auto_%s_%s", name, lowerASCII(c.Name))
			idx := &Index{Name: iname, TableName: t.Name, Cols: []int{i}, Unique: true}
			t.mu.Lock()
			if err := t.buildIndex(idx); err != nil {
				t.mu.Unlock()
				return errResult(err)
			}
			t.indexes[iname] = idx
			t.indexOrder = append(t.indexOrder, idx)
			t.mu.Unlock()
		}
	}
	return okResult(fmt.Sprintf("建表 %s (%d 列%s)", st.Name, len(cols), ternary(autoIdx > 0, fmt.Sprintf(", 自动建 %d 个唯一索引", autoIdx), "")))
}

func (e *Engine) execCreateIndex(tx *Tx, st *CreateIndexStmt) *Result {
	t, err := e.tableLookup(st.Table)
	if err != nil {
		return errResult(err)
	}
	iname := lowerASCII(st.Name)
	t.mu.Lock()
	if _, exists := t.indexes[iname]; exists {
		t.mu.Unlock()
		if st.IfNotExists {
			return okResult(fmt.Sprintf("索引 %s 已存在, IF NOT EXISTS 跳过", st.Name))
		}
		return errResult(dbErr(ErrIndexExists, "索引 %q 已存在", st.Name))
	}
	colIdx := make([]int, 0, len(st.Cols))
	var colNames []string
	for _, cn := range st.Cols {
		idx, col, ok := t.columnIndex(cn)
		if !ok {
			t.mu.Unlock()
			return errResult(dbErr(ErrUnknownColumn, "索引列 %q 不属于表 %s", cn, st.Table))
		}
		colIdx = append(colIdx, idx)
		colNames = append(colNames, col.Name)
	}
	idx := &Index{Name: st.Name, TableName: t.Name, Cols: colIdx, Unique: st.Unique}
	if err := t.buildIndex(idx); err != nil {
		t.mu.Unlock()
		return errResult(err)
	}
	t.indexes[iname] = idx
	t.indexOrder = append(t.indexOrder, idx)
	tx.undo = append(tx.undo, &undoEntry{kind: undoCreateIndex, table: t, index: idx})
	t.mu.Unlock()
	return &Result{OK: true, IndexUsed: "", Message: fmt.Sprintf("在 %s(%s) 上创建%s索引 %s, 已构建 %d 个键",
		t.Name, joinStrings(colNames, ", "), ternary(st.Unique, "唯一", ""), st.Name, len(idx.entries))}
}

func (e *Engine) execDropTable(tx *Tx, st *DropTableStmt) *Result {
	name := lowerASCII(st.Name)
	e.mu.Lock()
	t, ok := e.tables[name]
	if !ok {
		e.mu.Unlock()
		if st.IfExists {
			return okResult(fmt.Sprintf("表 %s 不存在, IF EXISTS 跳过", st.Name))
		}
		return errResult(dbErr(ErrUnknownTable, "表 %q 不存在", st.Name))
	}
	cursorCount := 0
	e.curMu.RLock()
	for _, c := range e.cursorReg {
		if c.TableName == t.Name && c.Open {
			cursorCount++
		}
	}
	e.curMu.RUnlock()
	if cursorCount > 0 {
		e.mu.Unlock()
		return errResult(dbErr(ErrTableHasCursors, "表 %s 仍有 %d 个打开的游标, 请先 CLOSE 后再 DROP TABLE", st.Name, cursorCount))
	}
	delete(e.tables, name)
	tx.undo = append(tx.undo, &undoEntry{kind: undoDropTable, table: t})
	e.mu.Unlock()
	return okResult(fmt.Sprintf("表 %s 已删除", st.Name))
}

func (e *Engine) execDropIndex(tx *Tx, st *DropIndexStmt) *Result {
	if st.Table == "" {
		return e.dropIndexByName(tx, st.Name, st.IfExists)
	}
	t, err := e.tableLookup(st.Table)
	if err != nil {
		return errResult(err)
	}
	iname := lowerASCII(st.Name)
	t.mu.Lock()
	idx, ok := t.indexes[iname]
	if !ok {
		t.mu.Unlock()
		if st.IfExists {
			return okResult(fmt.Sprintf("索引 %s 不存在, IF EXISTS 跳过", st.Name))
		}
		return errResult(dbErr(ErrUnknownIndex, "索引 %q 不存在于表 %s", st.Name, t.Name))
	}
	delete(t.indexes, iname)
	for i, ix := range t.indexOrder {
		if ix == idx {
			t.indexOrder = append(t.indexOrder[:i], t.indexOrder[i+1:]...)
			break
		}
	}
	tx.undo = append(tx.undo, &undoEntry{kind: undoDropIndex, table: t, index: idx})
	t.mu.Unlock()
	return okResult(fmt.Sprintf("索引 %s 已删除", st.Name))
}

func (e *Engine) dropIndexByName(tx *Tx, name string, ifExists bool) *Result {
	iname := lowerASCII(name)
	e.mu.RLock()
	var t *Table
	for _, tb := range e.tables {
		tb.mu.RLock()
		if _, ok := tb.indexes[iname]; ok {
			t = tb
		}
		tb.mu.RUnlock()
		if t != nil {
			break
		}
	}
	e.mu.RUnlock()
	if t == nil {
		if ifExists {
			return okResult(fmt.Sprintf("索引 %s 不存在, IF EXISTS 跳过", name))
		}
		return errResult(dbErr(ErrUnknownIndex, "索引 %q 不存在", name))
	}
	return e.execDropIndex(tx, &DropIndexStmt{Name: name, IfExists: ifExists, Table: t.Name})
}

func (e *Engine) execShowTables() *Result {
	e.mu.RLock()
	names := make([]string, 0, len(e.tables))
	for n := range e.tables {
		names = append(names, n)
	}
	e.mu.RUnlock()
	sort.Strings(names)
	rows := make([][]any, 0, len(names))
	for _, n := range names {
		rows = append(rows, []any{n})
	}
	return &Result{OK: true, Columns: []ColInfo{{Name: "table_name"}}, Rows: rows, Message: fmt.Sprintf("%d 张表", len(names))}
}

// ---------- DML ----------

func (e *Engine) execInsert(ctx context.Context, tx *Tx, st *InsertStmt) *Result {
	t, err := e.tableLookup(st.Table)
	if err != nil {
		return errResult(err)
	}
	resolve := func(name string) int {
		idx, _, ok := t.columnIndex(name)
		if ok {
			return idx
		}
		return -1
	}
	colPositions := make([]int, len(st.Cols))
	if len(st.Cols) > 0 {
		for j, cn := range st.Cols {
			idx, _, ok := t.columnIndex(cn)
			if !ok {
				return errResult(dbErr(ErrUnknownColumn, "插入列 %q 不属于表 %s", cn, t.Name))
			}
			colPositions[j] = idx
		}
	}
	var affected int64
	for ri, exprRow := range st.Rows {
		data := make([]any, len(t.Cols))
		for i, c := range t.Cols {
			if c.HasDefault {
				v, cerr := coerceValue(c.Default, c.Type)
				if cerr != nil {
					return errResult(cerr)
				}
				data[i] = v
			}
		}
		if len(st.Cols) == 0 {
			if len(exprRow) != len(t.Cols) {
				return errResult(dbErr(ErrParse, "第 %d 行: 值数量 %d 与列数量 %d 不一致", ri+1, len(exprRow), len(t.Cols)))
			}
			for i, ex := range exprRow {
				v, err := e.evalInsertExpr(ex, data, resolve)
				if err != nil {
					return errResult(err)
				}
				c := t.Cols[i]
				cv, err := coerceValue(v, c.Type)
				if err != nil {
					return errResult(err)
				}
				data[i] = cv
			}
		} else {
			if len(exprRow) != len(st.Cols) {
				return errResult(dbErr(ErrParse, "第 %d 行: 值数量 %d 与指定列数量 %d 不一致", ri+1, len(exprRow), len(st.Cols)))
			}
			for j, ex := range exprRow {
				ci := colPositions[j]
				c := t.Cols[ci]
				if _, ok := ex.(*DefaultExpr); ok {
					if c.HasDefault {
						cv, _ := coerceValue(c.Default, c.Type)
						data[ci] = cv
					} else {
						data[ci] = nil
					}
					continue
				}
				v, err := e.evalInsertExpr(ex, data, resolve)
				if err != nil {
					return errResult(err)
				}
				cv, err := coerceValue(v, c.Type)
				if err != nil {
					return errResult(err)
				}
				data[ci] = cv
			}
		}
		for i, c := range t.Cols {
			if c.NotNull && data[i] == nil {
				return errResult(dbErr(ErrNotNull, "列 %q 不允许 NULL (第 %d 行)", c.Name, ri+1))
			}
		}
		// Resolve rowid (INTEGER PRIMARY KEY is the rowid alias).
		var rid int64
		var reusePrev *RowVersion
		explicitPK := t.PKCol >= 0 && data[t.PKCol] != nil
		if explicitPK {
			id, ok := data[t.PKCol].(int64)
			if !ok {
				return errResult(dbErr(ErrPKViolation, "INTEGER PRIMARY KEY 列必须是整数, 得到 %T", data[t.PKCol]))
			}
			rid = id
			// Coordinate with a concurrent delete/update of the same PK row
			// (lock ordering: lock manager before table mutex).
			if err := e.lm.Acquire(ctx, tx, LockKey{Table: t.Name, RowID: rid}); err != nil {
				return errResult(err)
			}
		}
		t.mu.Lock()
		switch {
		case t.PKCol >= 0 && data[t.PKCol] == nil:
			rid = t.nextRowID + 1
			t.nextRowID = rid
			data[t.PKCol] = rid
		case t.PKCol < 0:
			t.nextRowID++
			rid = t.nextRowID
		default:
			if rid > t.nextRowID {
				t.nextRowID = rid
			}
		}
		// A live chain head means the PK is taken. A deleted tombstone head
		// may be reused: delete-then-reinsert of the same primary key is
		// allowed and the version chain keeps the old delete for undo.
		if ch := t.rows[rid]; ch != nil && ch.Head != nil && !ch.Head.Deleted {
			t.mu.Unlock()
			return errResult(dbErr(ErrPKViolation, "主键/rowid %d 已存在", rid))
		} else if ch := t.rows[rid]; ch != nil && ch.Head != nil && ch.Head.Deleted {
			reusePrev = ch.Head
		}
		// Unique constraints against current heads.
		for _, idx := range t.indexOrder {
			if !idx.Unique {
				continue
			}
			key := idx.keyOf(data)
			if e2 := idx.findEntry(key); e2 != nil {
				for _, r := range e2.rowIDs {
					if r != rid {
						t.mu.Unlock()
						return errResult(msgErr(ErrUniqueViolation, fmtUnique(idx, key)))
					}
				}
			}
		}
		v := &RowVersion{Tx: tx, Data: data, Prev: reusePrev}
		if ch := t.rows[rid]; ch != nil {
			ch.Head = v
		} else {
			t.rows[rid] = &RowChain{RowID: rid, Head: v}
		}
		if err := t.indexAddRow(rid, data); err != nil {
			t.mu.Unlock()
			return errResult(err)
		}
		t.uncommittedWrites++
		tx.undo = append(tx.undo, &undoEntry{kind: undoInsertRow, table: t, rowID: rid, newV: v, prev: reusePrev})
		t.mu.Unlock()
		affected++
	}
	return &Result{OK: true, Affected: affected, Message: fmt.Sprintf("插入 %d 行到 %s", affected, t.Name)}
}

func (e *Engine) evalInsertExpr(ex Expr, data []any, resolve func(string) int) (any, error) {
	if _, ok := ex.(*DefaultExpr); ok {
		return nil, nil
	}
	return evalExprCtx(ex, data, resolve)
}

// targetRows collects rowids affected by an UPDATE/DELETE ... WHERE.
func (e *Engine) targetRowIDs(t *Table, tx *Tx, where Expr) ([]int64, *queryResult, error) {
	if where == nil {
		qr, err := e.executeQuery(tx, &SelectStmt{Table: t.Name})
		if err != nil {
			return nil, nil, err
		}
		ids := make([]int64, len(qr.Entries))
		for i, en := range qr.Entries {
			ids[i] = en.RID
		}
		return ids, qr, nil
	}
	qr, err := e.executeQuery(tx, &SelectStmt{Table: t.Name, Where: where})
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, len(qr.Entries))
	for i, en := range qr.Entries {
		ids[i] = en.RID
	}
	return ids, qr, nil
}

func (e *Engine) execUpdate(ctx context.Context, s *Session, tx *Tx, st *UpdateStmt) *Result {
	t, err := e.tableLookup(st.Table)
	if err != nil {
		return errResult(err)
	}
	resolve := func(name string) int {
		idx, _, ok := t.columnIndex(name)
		if ok {
			return idx
		}
		return -1
	}
	setCols := make([]int, len(st.Set))
	for j, item := range st.Set {
		ci, c, ok := t.columnIndex(item.Col)
		if !ok {
			return errResult(dbErr(ErrUnknownColumn, "SET 列 %q 不属于表 %s", item.Col, t.Name))
		}
		if c.PK && c.Type == TypeInt {
			// INTEGER PRIMARY KEY 是 rowid 别名, 本实现不允许 UPDATE 修改它
			// (需要改主键请删除后重新插入); 这样行锁 key 与游标 rowid 永远稳定。
			return errResult(dbErr(ErrUnsupported, "不允许 UPDATE INTEGER PRIMARY KEY 列 %q (它是内部 rowid 别名); 请删除该行后重新插入", item.Col))
		}
		setCols[j] = ci
	}

	var targets []int64
	if st.CurrentOf != "" {
		_, rid, verr := e.resolveCurrentOf(s, tx, st.CurrentOf, t.Name)
		if verr != nil {
			return errResult(verr)
		}
		targets = []int64{rid}
	} else {
		ids, _, err := e.targetRowIDs(t, tx, st.Where)
		if err != nil {
			return errResult(err)
		}
		targets = ids
	}

	var affected int64
	for _, rid := range targets {
		if err := e.lm.Acquire(ctx, tx, LockKey{Table: t.Name, RowID: rid}); err != nil {
			return errResult(err)
		}
		t.mu.Lock()
		ch := t.rows[rid]
		if ch == nil || ch.Head == nil || ch.Head.Deleted {
			t.mu.Unlock()
			continue
		}
		cur := ch.Head
		newData := append([]any(nil), cur.Data...)
		for j, item := range st.Set {
			ci := setCols[j]
			c := t.Cols[ci]
			var val any
			if _, ok := item.Val.(*DefaultExpr); ok {
				if c.HasDefault {
					val, _ = coerceValue(c.Default, c.Type)
				}
			} else {
				v, eerr := evalExprCtx(item.Val, cur.Data, resolve)
				if eerr != nil {
					t.mu.Unlock()
					return errResult(eerr)
				}
				cv, cerr := coerceValue(v, c.Type)
				if cerr != nil {
					t.mu.Unlock()
					return errResult(cerr)
				}
				val = cv
			}
			newData[ci] = val
		}
		for i, c := range t.Cols {
			if c.NotNull && newData[i] == nil {
				t.mu.Unlock()
				return errResult(dbErr(ErrNotNull, "更新后列 %q 为 NULL, 违反 NOT NULL", c.Name))
			}
		}
		for _, idx := range t.indexOrder {
			if !idx.Unique {
				continue
			}
			key := idx.keyOf(newData)
			if e2 := idx.findEntry(key); e2 != nil {
				for _, r := range e2.rowIDs {
					if r != rid {
						t.mu.Unlock()
						return errResult(msgErr(ErrUniqueViolation, fmtUnique(idx, key)))
					}
				}
			}
		}
		v := &RowVersion{Tx: tx, Data: newData, Prev: cur}
		ch.Head = v
		t.indexSwap(rid, cur.Data, newData)
		t.uncommittedWrites++
		tx.undo = append(tx.undo, &undoEntry{kind: undoUpdateRow, table: t, rowID: rid, prev: cur, newV: v})
		t.mu.Unlock()
		affected++
	}
	return &Result{OK: true, Affected: affected, Message: fmt.Sprintf("更新 %d 行", affected)}
}

func (e *Engine) execDelete(ctx context.Context, s *Session, tx *Tx, st *DeleteStmt) *Result {
	t, err := e.tableLookup(st.Table)
	if err != nil {
		return errResult(err)
	}
	var targets []int64
	if st.CurrentOf != "" {
		_, rid, verr := e.resolveCurrentOf(s, tx, st.CurrentOf, t.Name)
		if verr != nil {
			return errResult(verr)
		}
		targets = []int64{rid}
	} else {
		ids, _, err := e.targetRowIDs(t, tx, st.Where)
		if err != nil {
			return errResult(err)
		}
		targets = ids
	}
	var affected int64
	for _, rid := range targets {
		if err := e.lm.Acquire(ctx, tx, LockKey{Table: t.Name, RowID: rid}); err != nil {
			return errResult(err)
		}
		t.mu.Lock()
		ch := t.rows[rid]
		if ch == nil || ch.Head == nil || ch.Head.Deleted {
			t.mu.Unlock()
			continue
		}
		cur := ch.Head
		v := &RowVersion{Tx: tx, Deleted: true, Prev: cur}
		ch.Head = v
		t.indexSwap(rid, cur.Data, nil)
		t.uncommittedWrites++
		tx.undo = append(tx.undo, &undoEntry{kind: undoDeleteRow, table: t, rowID: rid, prev: cur, newV: v})
		t.mu.Unlock()
		affected++
	}
	return &Result{OK: true, Affected: affected, Message: fmt.Sprintf("删除 %d 行", affected)}
}

func (e *Engine) execSelect(ctx context.Context, tx *Tx, st *SelectStmt) *Result {
	qr, err := e.executeQuery(tx, st)
	if err != nil {
		return errResult(err)
	}
	cols, err := outputColumns(qr.Table, st)
	if err != nil {
		return errResult(err)
	}
	rows := make([][]any, 0, len(qr.Entries))
	for _, en := range qr.Entries {
		vals, err := projectRowForTable(qr.Table, st, en.Data)
		if err != nil {
			return errResult(err)
		}
		rows = append(rows, vals)
	}
	res := &Result{OK: true, Columns: cols, Rows: rows, IndexUsed: qr.IndexUsed,
		Message: fmt.Sprintf("返回 %d 行%s", len(rows), ternary(qr.IndexUsed != "", " (使用索引 "+qr.IndexUsed+")", ""))}
	if st.ForUpdate {
		// Lock every result row in result order.
		for _, en := range qr.Entries {
			if err := e.lm.Acquire(ctx, tx, LockKey{Table: qr.Table.Name, RowID: en.RID}); err != nil {
				return errResult(err)
			}
		}
		res.Message += "; 已对 " + itoa(int64(len(qr.Entries))) + " 行加排他行锁 (随事务/保存点水位释放)"
	}
	return res
}

// ---------- state / graph / catalog ----------

func (s *Session) buildState() *SessionState {
	st := &SessionState{
		ID: s.ID, CreatedAt: s.CreatedAt, LastSQL: s.LastSQL, HoldCursors: len(s.holds),
		Savepoints: []Savepoint{}, Locks: []HeldLock{}, Cursors: []*CursorInfo{},
	}
	lockFirst := map[string]int{}
	if s.tx != nil {
		st.InTx = true
		st.TxID = s.tx.ID
		st.Savepoints = make([]Savepoint, 0, len(s.tx.sps))
		for _, sp := range s.tx.sps {
			st.Savepoints = append(st.Savepoints, *sp)
		}
		for i, acq := range s.tx.lockAcqs {
			if _, ok := lockFirst[acq.Key]; !ok {
				lockFirst[acq.Key] = i
			}
		}
		for key, firstIdx := range lockFirst {
			lk := parseLockKey(key)
			hl := HeldLock{
				Resource: key, Table: lk.Table, RowID: lk.RowID, Mode: "X",
				Count: s.tx.lockCnt[key], AcqIndex: firstIdx,
				SinceSavepoint: s.lockSinceLabel(firstIdx),
			}
			st.Locks = append(st.Locks, hl)
		}
		sort.Slice(st.Locks, func(i, j int) bool { return st.Locks[i].Resource < st.Locks[j].Resource })
		for _, c := range s.tx.cursors {
			st.Cursors = append(st.Cursors, c.info(s.eng, s.tx))
		}
	}
	for _, c := range s.holds {
		st.Cursors = append(st.Cursors, c.info(s.eng, s.tx))
	}
	sort.Slice(st.Cursors, func(i, j int) bool { return st.Cursors[i].Name < st.Cursors[j].Name })
	return st
}

// lockSinceLabel returns the name of the latest savepoint established before
// the acquisition at lock-acq index firstIdx (i.e. the savepoint after which
// the lock was taken), or "事务开始前/最早保存点之前".
func (s *Session) lockSinceLabel(firstIdx int) string {
	if s.tx == nil {
		return ""
	}
	label := "事务开始 (早于所有保存点)"
	for _, sp := range s.tx.sps {
		if sp.LockLen <= firstIdx {
			label = fmt.Sprintf("保存点 %s (depth %d) 之后", sp.Name, sp.Depth)
		} else {
			break
		}
	}
	return label
}

// State returns a fresh snapshot when the session mutex is free; otherwise it
// returns the last cached snapshot flagged Busy (statement blocked, e.g. on a
// lock wait).
func (s *Session) State() *SessionState {
	if s.mu.TryLock() {
		st := s.buildState()
		s.cache.Store(st)
		s.mu.Unlock()
		return st
	}
	if c := s.cache.Load(); c != nil {
		cp := *c
		cp.Busy = true
		return &cp
	}
	return &SessionState{ID: s.ID, Busy: true, CreatedAt: s.CreatedAt}
}

func (e *Engine) Graph() GraphResponse {
	edges := e.lm.snapshotEdges(func(txID int64) string {
		e.mu.RLock()
		s := e.txSess[txID]
		e.mu.RUnlock()
		if s == nil {
			return ""
		}
		return s.ID
	})
	e.mu.RLock()
	ids := make([]string, 0, len(e.sessions))
	for id := range e.sessions {
		ids = append(ids, id)
	}
	e.mu.RUnlock()
	sort.Strings(ids)
	sessions := make([]*SessionState, 0, len(ids))
	for _, id := range ids {
		if s, ok := e.GetSession(id); ok {
			sessions = append(sessions, s.State())
		}
	}
	return GraphResponse{Sessions: sessions, Edges: edgesOrEmpty(edges)}
}

func edgesOrEmpty(e []WaitEdge) []WaitEdge {
	if e == nil {
		return []WaitEdge{}
	}
	return e
}

func (e *Engine) Catalog() []TableInfo {
	e.mu.RLock()
	names := make([]string, 0, len(e.tables))
	for n := range e.tables {
		names = append(names, n)
	}
	e.mu.RUnlock()
	sort.Strings(names)
	out := make([]TableInfo, 0, len(names))
	for _, n := range names {
		t, ok := e.GetTable(n)
		if !ok {
			continue
		}
		ti := TableInfo{Name: t.Name}
		for _, c := range t.Cols {
			ti.Columns = append(ti.Columns, ColumnInfo{
				Name: c.Name, Type: c.Type.Name(), PK: c.PK, NotNull: c.NotNull,
				Unique: c.Unique, HasDefault: c.HasDefault,
			})
		}
		t.mu.RLock()
		for _, ix := range t.indexOrder {
			colNames := make([]string, len(ix.Cols))
			for i, ci := range ix.Cols {
				colNames[i] = t.Cols[ci].Name
			}
			ti.Indexes = append(ti.Indexes, IndexInfo{Name: ix.Name, Columns: colNames, Unique: ix.Unique, Keys: len(ix.entries)})
		}
		for _, ch := range t.rows {
			if ch.Head != nil && !ch.Head.Deleted {
				ti.Rows++
			}
		}
		t.mu.RUnlock()
		out = append(out, ti)
	}
	return out
}

func (e *Engine) GetTable(name string) (*Table, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	t, ok := e.tables[lowerASCII(name)]
	return t, ok
}

// tableLookup resolves a table by name or returns a stable DBError.
func (e *Engine) tableLookup(name string) (*Table, error) {
	t, ok := e.GetTable(name)
	if !ok {
		return nil, dbErr(ErrUnknownTable, "表 %q 不存在", name)
	}
	return t, nil
}

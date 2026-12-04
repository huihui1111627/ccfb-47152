package engine

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// DumbEngine is the deliberately naive reference implementation requested by
// the self-test: every SAVEPOINT stores a complete deep copy of the whole
// database state (schema + rows + indexes); ROLLBACK TO restores a copy of that
// snapshot; RELEASE just drops the snapshot. It is single-session and has no
// lock manager / MVCC — its purpose is to be an independent oracle for
// savepoint/transaction/cursor observable behavior in the deterministic
// differential test. It shares only the SQL front-end (lexer/parser), value
// rules, expression evaluator and pure cursor navigation with the real engine.

type dumbState struct {
	tables map[string]*Table
}

type dumbSnap struct {
	name  string
	state *dumbState
}

type DumbCursor struct {
	Name      string
	Stmt      *SelectStmt
	TableName string
	Hold      bool
	ForUpdate bool
	Scroll    bool

	Open   bool
	RowIDs []int64
	Pos    int
	Status NavStatus

	Columns []ColInfo
}

type dumbSession struct {
	inTx    bool
	snaps   []*dumbSnap
	cursors map[string]*DumbCursor
	holds   map[string]*DumbCursor
}

// DumbEngine is the oracle.
type DumbEngine struct {
	mu    sync.Mutex
	state *dumbState
	sess  *dumbSession
}

func NewDumbEngine() *DumbEngine {
	return &DumbEngine{
		state: &dumbState{tables: map[string]*Table{}},
		sess:  &dumbSession{cursors: map[string]*DumbCursor{}, holds: map[string]*DumbCursor{}},
	}
}

func (d *DumbEngine) cloneState() *dumbState {
	ns := &dumbState{tables: make(map[string]*Table, len(d.state.tables))}
	for name, t := range d.state.tables {
		nt := newTable(t.Name, t.Cols)
		nt.PKCol = t.PKCol
		nt.nextRowID = t.nextRowID
		for rid, ch := range t.rows {
			nc := &RowChain{RowID: rid}
			if ch.Head != nil {
				nc.Head = &RowVersion{Data: cloneAnySlice(ch.Head.Data), Deleted: ch.Head.Deleted}
			}
			nt.rows[rid] = nc
		}
		for _, ix := range t.indexOrder {
			nix := &Index{Name: ix.Name, TableName: ix.TableName, Cols: append([]int(nil), ix.Cols...), Unique: ix.Unique}
			for _, e := range ix.entries {
				nix.entries = append(nix.entries, idxEntry{
					key:    cloneAnySlice(e.key),
					rowIDs: append([]int64(nil), e.rowIDs...),
				})
			}
			nt.indexes[lowerASCII(ix.Name)] = nix
			nt.indexOrder = append(nt.indexOrder, nix)
		}
		ns.tables[name] = nt
	}
	return ns
}

func cloneAnySlice(in []any) []any {
	if in == nil {
		return nil
	}
	out := make([]any, len(in))
	copy(out, in)
	return out
}

func (d *DumbEngine) table(name string) (*Table, error) {
	t, ok := d.state.tables[lowerASCII(name)]
	if !ok {
		return nil, dbErr(ErrUnknownTable, "表 %q 不存在", name)
	}
	return t, nil
}

// ExecSQL runs one SQL text (possibly multiple statements) against the oracle.
func (d *DumbEngine) ExecSQL(ctx context.Context, sql string) *Result {
	d.mu.Lock()
	defer d.mu.Unlock()
	start := time.Now()
	stmts, perr := Parse(sql)
	if perr != nil {
		r := errResult(perr)
		r.SQL = sql
		r.ElapsedNs = time.Since(start).Nanoseconds()
		return r
	}
	var last *Result
	for _, st := range stmts {
		last = d.execOne(st)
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

func (d *DumbEngine) execOne(st Stmt) *Result {
	s := d.sess
	switch x := st.(type) {
	case *BeginStmt:
		if s.inTx {
			return &Result{OK: true, Message: "already in transaction"}
		}
		s.inTx = true
		s.snaps = []*dumbSnap{{name: "__begin__", state: d.cloneState()}}
		return okResult("begin")
	case *CommitStmt:
		if !s.inTx {
			return okResult("autocommit: commit no-op")
		}
		s.inTx = false
		s.snaps = nil
		for name, c := range s.cursors {
			if c.Hold {
				s.holds[name] = c
			} else {
				c.Open = false
				c.Status = NavClosed
			}
		}
		s.cursors = map[string]*DumbCursor{}
		return okResult("commit")
	case *RollbackStmt:
		if x.ToSavepoint != "" {
			if !s.inTx {
				s.inTx = true
				s.snaps = []*dumbSnap{{name: "__begin__", state: d.cloneState()}}
			}
			return d.rollbackTo(x.ToSavepoint)
		}
		if !s.inTx {
			return okResult("autocommit: rollback no-op")
		}
		if len(s.snaps) > 0 {
			d.state = d.cloneStateOf(s.snaps[0].state)
		}
		s.inTx = false
		s.snaps = nil
		for _, c := range s.cursors {
			c.Open = false
			c.Status = NavClosed
		}
		for _, c := range s.holds {
			c.Open = false
			c.Status = NavClosed
		}
		s.cursors = map[string]*DumbCursor{}
		s.holds = map[string]*DumbCursor{}
		return okResult("rollback")
	case *SavepointStmt:
		if !s.inTx {
			s.inTx = true
			s.snaps = []*dumbSnap{{name: "__begin__", state: d.cloneState()}}
		}
		s.snaps = append(s.snaps, &dumbSnap{name: x.Name, state: d.cloneState()})
		return okResult(fmt.Sprintf("savepoint %s depth %d", x.Name, len(s.snaps)))
	case *ReleaseStmt:
		idx := d.findSnap(x.Name)
		if idx < 0 {
			return errResult(dbErr(ErrSavepointNotFound, "保存点 %q 不存在", x.Name))
		}
		s.snaps = s.snaps[:idx]
		return okResult("release")
	case *CreateTableStmt:
		return d.mutating(func() *Result { return d.createTable(x) })
	case *CreateIndexStmt:
		return d.mutating(func() *Result { return d.createIndex(x) })
	case *DropTableStmt:
		return d.mutating(func() *Result { return d.dropTable(x) })
	case *DropIndexStmt:
		return d.mutating(func() *Result { return d.dropIndex(x) })
	case *ShowTablesStmt:
		return d.showTables()
	case *InsertStmt:
		return d.mutating(func() *Result { return d.insert(x) })
	case *UpdateStmt:
		return d.mutating(func() *Result { return d.update(x) })
	case *DeleteStmt:
		return d.mutating(func() *Result { return d.del(x) })
	case *SelectStmt:
		return d.selectQuery(x)
	case *DeclareStmt:
		// Align with the real engine: declaring a cursor outside an explicit
		// transaction opens a session transaction scope (so FOR UPDATE locks
		// and cursor lifetime have a home).
		if !s.inTx {
			s.inTx = true
			s.snaps = []*dumbSnap{{name: "__begin__", state: d.cloneState()}}
		}
		return d.declare(x)
	case *OpenStmt:
		return d.open(x)
	case *FetchStmt:
		return d.fetch(x.Name, x.Dir, x.N, true)
	case *MoveStmt:
		return d.fetch(x.Name, x.Dir, x.N, false)
	case *CloseStmt:
		return d.close(x.Name)
	}
	return errResult(dbErr(ErrUnsupported, "dumb: unsupported %T", st))
}

// mutating provides statement atomicity via a full pre-statement copy.
func (d *DumbEngine) mutating(fn func() *Result) *Result {
	backup := d.cloneState()
	r := fn()
	if !r.OK {
		d.state = backup
	}
	return r
}

func (d *DumbEngine) cloneStateOf(s *dumbState) *dumbState {
	old := d.state
	d.state = s
	cp := d.cloneState()
	d.state = old
	return cp
}

func (d *DumbEngine) findSnap(name string) int {
	for i := len(d.sess.snaps) - 1; i >= 0; i-- {
		if d.sess.snaps[i].name == name {
			return i
		}
	}
	return -1
}

func (d *DumbEngine) rollbackTo(name string) *Result {
	idx := d.findSnap(name)
	if idx < 0 {
		names := ""
		for _, sp := range d.sess.snaps {
			if sp.name != "__begin__" {
				names += sp.name + " "
			}
		}
		return errResult(dbErr(ErrSavepointNotFound, "保存点 %q 不存在; 当前栈: %s", name, names))
	}
	sp := d.sess.snaps[idx]
	// Restore an independent copy so the snapshot stays reusable.
	d.state = d.cloneStateOf(sp.state)
	d.sess.snaps = d.sess.snaps[:idx+1]
	return okResult("rollback to savepoint")
}

// ---------- DDL ----------

func (d *DumbEngine) createTable(st *CreateTableStmt) *Result {
	name := lowerASCII(st.Name)
	if _, ok := d.state.tables[name]; ok {
		if st.IfNotExists {
			return okResult("exists")
		}
		return errResult(dbErr(ErrTableExists, "表 %q 已存在", st.Name))
	}
	cols := make([]*Column, 0, len(st.Cols))
	for _, cd := range st.Cols {
		cols = append(cols, &Column{Name: cd.Name, Type: cd.Type, TypeName: cd.TypeText,
			PK: cd.PK, NotNull: cd.NotNull || cd.PK, Unique: cd.Unique, Default: cd.Default, HasDefault: cd.HasDefault})
	}
	t := newTable(st.Name, cols)
	d.state.tables[name] = t
	for i, c := range cols {
		if c.Unique || (c.PK && c.Type != TypeInt) {
			idx := &Index{Name: fmt.Sprintf("__auto_%s_%s", name, lowerASCII(c.Name)), TableName: t.Name, Cols: []int{i}, Unique: true}
			if err := t.buildIndex(idx); err != nil {
				return errResult(err)
			}
			t.indexes[lowerASCII(idx.Name)] = idx
			t.indexOrder = append(t.indexOrder, idx)
		}
	}
	return okResult("created")
}

func (d *DumbEngine) createIndex(st *CreateIndexStmt) *Result {
	t, err := d.table(st.Table)
	if err != nil {
		return errResult(err)
	}
	iname := lowerASCII(st.Name)
	if _, ok := t.indexes[iname]; ok {
		if st.IfNotExists {
			return okResult("exists")
		}
		return errResult(dbErr(ErrIndexExists, "索引已存在"))
	}
	ci := make([]int, 0, len(st.Cols))
	for _, cn := range st.Cols {
		idx, _, ok := t.columnIndex(cn)
		if !ok {
			return errResult(dbErr(ErrUnknownColumn, "未知列 %s", cn))
		}
		ci = append(ci, idx)
	}
	ix := &Index{Name: st.Name, TableName: t.Name, Cols: ci, Unique: st.Unique}
	if err := t.buildIndex(ix); err != nil {
		return errResult(err)
	}
	t.indexes[iname] = ix
	t.indexOrder = append(t.indexOrder, ix)
	return &Result{OK: true, Message: "index created"}
}

func (d *DumbEngine) dropTable(st *DropTableStmt) *Result {
	name := lowerASCII(st.Name)
	t, ok := d.state.tables[name]
	if !ok {
		if st.IfExists {
			return okResult("missing")
		}
		return errResult(dbErr(ErrUnknownTable, "表不存在"))
	}
	for _, c := range d.sess.cursors {
		if c.Open && c.TableName == t.Name {
			return errResult(dbErr(ErrTableHasCursors, "表有打开的游标"))
		}
	}
	for _, c := range d.sess.holds {
		if c.Open && c.TableName == t.Name {
			return errResult(dbErr(ErrTableHasCursors, "表有打开的游标"))
		}
	}
	delete(d.state.tables, name)
	return okResult("dropped")
}

func (d *DumbEngine) dropIndex(st *DropIndexStmt) *Result {
	if st.Table != "" {
		t, err := d.table(st.Table)
		if err != nil {
			return errResult(err)
		}
		return d.dropIndexOn(t, st.Name, st.IfExists)
	}
	iname := lowerASCII(st.Name)
	for _, t := range d.state.tables {
		if _, ok := t.indexes[iname]; ok {
			return d.dropIndexOn(t, st.Name, st.IfExists)
		}
	}
	if st.IfExists {
		return okResult("missing")
	}
	return errResult(dbErr(ErrUnknownIndex, "索引不存在"))
}

func (d *DumbEngine) dropIndexOn(t *Table, name string, ifExists bool) *Result {
	iname := lowerASCII(name)
	ix, ok := t.indexes[iname]
	if !ok {
		if ifExists {
			return okResult("missing")
		}
		return errResult(dbErr(ErrUnknownIndex, "索引不存在"))
	}
	delete(t.indexes, iname)
	for i, x := range t.indexOrder {
		if x == ix {
			t.indexOrder = append(t.indexOrder[:i], t.indexOrder[i+1:]...)
			break
		}
	}
	return okResult("index dropped")
}

func (d *DumbEngine) showTables() *Result {
	names := make([]string, 0, len(d.state.tables))
	for n := range d.state.tables {
		names = append(names, n)
	}
	sortStrings(names)
	rows := make([][]any, 0, len(names))
	for _, n := range names {
		rows = append(rows, []any{n})
	}
	return &Result{OK: true, Columns: []ColInfo{{Name: "table_name"}}, Rows: rows}
}

// ---------- DML ----------

func dumbResolve(t *Table) func(string) int {
	return func(name string) int {
		idx, _, ok := t.columnIndex(name)
		if ok {
			return idx
		}
		return -1
	}
}

func (d *DumbEngine) insert(st *InsertStmt) *Result {
	t, err := d.table(st.Table)
	if err != nil {
		return errResult(err)
	}
	resolve := dumbResolve(t)
	pos := make([]int, len(st.Cols))
	for j, cn := range st.Cols {
		idx, _, ok := t.columnIndex(cn)
		if !ok {
			return errResult(dbErr(ErrUnknownColumn, "未知列 %s", cn))
		}
		pos[j] = idx
	}
	var affected int64
	for _, er := range st.Rows {
		data := make([]any, len(t.Cols))
		for i, c := range t.Cols {
			if c.HasDefault {
				v, _ := coerceValue(c.Default, c.Type)
				data[i] = v
			}
		}
		if len(st.Cols) == 0 {
			if len(er) != len(t.Cols) {
				return errResult(dbErr(ErrParse, "值数量不匹配"))
			}
			for i, ex := range er {
				v, err := evalExprCtx(ex, data, resolve)
				if err != nil {
					return errResult(err)
				}
				cv, err := coerceValue(v, t.Cols[i].Type)
				if err != nil {
					return errResult(err)
				}
				data[i] = cv
			}
		} else {
			if len(er) != len(st.Cols) {
				return errResult(dbErr(ErrParse, "值数量不匹配"))
			}
			for j, ex := range er {
				ci := pos[j]
				c := t.Cols[ci]
				if _, ok := ex.(*DefaultExpr); ok {
					if c.HasDefault {
						data[ci], _ = coerceValue(c.Default, c.Type)
					}
					continue
				}
				v, err := evalExprCtx(ex, data, resolve)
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
				return errResult(dbErr(ErrNotNull, "列 %s 不允许 NULL", c.Name))
			}
		}
		var rid int64
		if t.PKCol >= 0 {
			if pk, ok := data[t.PKCol].(int64); ok && pk != 0 {
				rid = pk
				if _, exists := t.rows[rid]; exists {
					return errResult(dbErr(ErrPKViolation, "主键 %d 已存在", rid))
				}
				if rid > t.nextRowID {
					t.nextRowID = rid
				}
			} else {
				t.nextRowID++
				rid = t.nextRowID
				data[t.PKCol] = rid
			}
		} else {
			t.nextRowID++
			rid = t.nextRowID
		}
		for _, ix := range t.indexOrder {
			if !ix.Unique {
				continue
			}
			key := ix.keyOf(data)
			if e := ix.findEntry(key); e != nil {
				for _, r := range e.rowIDs {
					if r != rid {
						return errResult(msgErr(ErrUniqueViolation, fmtUnique(ix, key)))
					}
				}
			}
		}
		t.rows[rid] = &RowChain{RowID: rid, Head: &RowVersion{Data: data}}
		if err := t.indexAddRow(rid, data); err != nil {
			return errResult(err)
		}
		affected++
	}
	return &Result{OK: true, Affected: affected, Message: "inserted"}
}

func (d *DumbEngine) queryRows(t *Table, st *SelectStmt) ([]qrow, error) {
	resolve := dumbResolve(t)
	if len(st.Select) > 0 {
		if _, err := outputColumns(t, st); err != nil {
			return nil, err
		}
	}
	ids := t.sortedRowIDs()
	var entries []qrow
	for _, rid := range ids {
		ch := t.rows[rid]
		if ch == nil || ch.Head == nil || ch.Head.Deleted {
			continue
		}
		data := ch.Head.Data
		if st.Where != nil {
			ok, err := evalWhereWith(st.Where, data, resolve)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		entries = append(entries, qrow{RID: rid, Data: data})
	}
	if len(st.Order) > 0 {
		keys := make([][]any, len(entries))
		for i, en := range entries {
			ks := make([]any, len(st.Order))
			for j, o := range st.Order {
				v, err := evalExprCtx(o.Col, en.Data, resolve)
				if err != nil {
					return nil, err
				}
				ks[j] = v
			}
			keys[i] = ks
		}
		sortQrows(entries, keys, st.Order)
	}
	off := st.Offset
	if off > 0 {
		if int(off) >= len(entries) {
			entries = nil
		} else {
			entries = entries[off:]
		}
	}
	if st.Limit != nil {
		lim := int(*st.Limit)
		if lim < 0 {
			lim = 0
		}
		if lim < len(entries) {
			entries = entries[:lim]
		}
	}
	return entries, nil
}

func sortQrows(entries []qrow, keys [][]any, order []OrderItem) {
	sort.SliceStable(entries, func(i, j int) bool {
		for k, o := range order {
			c, ok := compareValues(keys[i][k], keys[j][k])
			if !ok {
				si, sj := formatValue(keys[i][k]), formatValue(keys[j][k])
				if si != sj {
					c = boolToCmp(si < sj)
				} else {
					continue
				}
			}
			if c == 0 {
				continue
			}
			if o.Desc {
				return c > 0
			}
			return c < 0
		}
		return false
	})
}

func (d *DumbEngine) selectQuery(st *SelectStmt) *Result {
	t, err := d.table(st.Table)
	if err != nil {
		return errResult(err)
	}
	entries, err := d.queryRows(t, st)
	if err != nil {
		return errResult(err)
	}
	cols, err := outputColumns(t, st)
	if err != nil {
		return errResult(err)
	}
	rows := make([][]any, 0, len(entries))
	for _, en := range entries {
		vals, err := projectRowForTable(t, st, en.Data)
		if err != nil {
			return errResult(err)
		}
		rows = append(rows, vals)
	}
	return &Result{OK: true, Columns: cols, Rows: rows, Message: "select"}
}

func (d *DumbEngine) update(st *UpdateStmt) *Result {
	t, err := d.table(st.Table)
	if err != nil {
		return errResult(err)
	}
	resolve := dumbResolve(t)
	setIdx := make([]int, len(st.Set))
	for j, item := range st.Set {
		ci, c, ok := t.columnIndex(item.Col)
		if !ok {
			return errResult(dbErr(ErrUnknownColumn, "未知列 %s", item.Col))
		}
		if c.PK && c.Type == TypeInt {
			return errResult(dbErr(ErrUnsupported, "不允许 UPDATE INTEGER PRIMARY KEY 列 %q", item.Col))
		}
		setIdx[j] = ci
	}
	var targets []int64
	if st.CurrentOf != "" {
		c, rid, err := d.currentOf(st.CurrentOf, t.Name)
		if err != nil {
			return errResult(err)
		}
		_ = c
		targets = []int64{rid}
	} else {
		qst := &SelectStmt{Table: st.Table}
		if st.Where != nil {
			qst.Where = st.Where
		}
		es, err := d.queryRows(t, qst)
		if err != nil {
			return errResult(err)
		}
		for _, en := range es {
			targets = append(targets, en.RID)
		}
	}
	var affected int64
	for _, rid := range targets {
		ch := t.rows[rid]
		if ch == nil || ch.Head == nil || ch.Head.Deleted {
			continue
		}
		old := ch.Head.Data
		nd := cloneAnySlice(old)
		for j, item := range st.Set {
			ci := setIdx[j]
			c := t.Cols[ci]
			var val any
			if _, ok := item.Val.(*DefaultExpr); ok {
				if c.HasDefault {
					val, _ = coerceValue(c.Default, c.Type)
				}
			} else {
				v, err := evalExprCtx(item.Val, old, resolve)
				if err != nil {
					return errResult(err)
				}
				cv, err := coerceValue(v, c.Type)
				if err != nil {
					return errResult(err)
				}
				val = cv
			}
			nd[ci] = val
		}
		for i, c := range t.Cols {
			if c.NotNull && nd[i] == nil {
				return errResult(dbErr(ErrNotNull, "NOT NULL 违反"))
			}
		}
		for _, ix := range t.indexOrder {
			if !ix.Unique {
				continue
			}
			key := ix.keyOf(nd)
			if e := ix.findEntry(key); e != nil {
				for _, r := range e.rowIDs {
					if r != rid {
						return errResult(msgErr(ErrUniqueViolation, fmtUnique(ix, key)))
					}
				}
			}
		}
		ch.Head = &RowVersion{Data: nd}
		t.indexSwap(rid, old, nd)
		affected++
	}
	return &Result{OK: true, Affected: affected, Message: "updated"}
}

func (d *DumbEngine) del(st *DeleteStmt) *Result {
	t, err := d.table(st.Table)
	if err != nil {
		return errResult(err)
	}
	var targets []int64
	if st.CurrentOf != "" {
		_, rid, err := d.currentOf(st.CurrentOf, t.Name)
		if err != nil {
			return errResult(err)
		}
		targets = []int64{rid}
	} else {
		qst := &SelectStmt{Table: st.Table}
		if st.Where != nil {
			qst.Where = st.Where
		}
		es, err := d.queryRows(t, qst)
		if err != nil {
			return errResult(err)
		}
		for _, en := range es {
			targets = append(targets, en.RID)
		}
	}
	var affected int64
	for _, rid := range targets {
		ch := t.rows[rid]
		if ch == nil || ch.Head == nil || ch.Head.Deleted {
			continue
		}
		old := ch.Head.Data
		t.indexRemoveRow(rid, old)
		delete(t.rows, rid)
		affected++
	}
	return &Result{OK: true, Affected: affected, Message: "deleted"}
}

// ---------- cursors ----------

func (d *DumbEngine) findCursor(name string) (*DumbCursor, bool) {
	if c, ok := d.sess.cursors[name]; ok {
		return c, true
	}
	if c, ok := d.sess.holds[name]; ok {
		return c, true
	}
	return nil, false
}

func (d *DumbEngine) declare(x *DeclareStmt) *Result {
	if _, ok := d.findCursor(x.Name); ok {
		return errResult(dbErr(ErrCursorAlreadyOpen, "游标已存在"))
	}
	if x.Hold && x.Select.ForUpdate {
		return errResult(dbErr(ErrHoldForUpdate, "WITH HOLD 不能 FOR UPDATE"))
	}
	t, err := d.table(x.Select.Table)
	if err != nil {
		return errResult(err)
	}
	cols, err := outputColumns(t, x.Select)
	if err != nil {
		return errResult(err)
	}
	c := &DumbCursor{Name: x.Name, Stmt: x.Select, TableName: t.Name, Hold: x.Hold,
		ForUpdate: x.Select.ForUpdate, Scroll: x.Scroll, Columns: cols, Pos: -1, Status: "declared"}
	d.sess.cursors[x.Name] = c
	return okResult("declared")
}

func (d *DumbEngine) open(x *OpenStmt) *Result {
	c, ok := d.findCursor(x.Name)
	if !ok {
		return errResult(dbErr(ErrCursorNotFound, "游标不存在"))
	}
	if c.Open {
		return errResult(dbErr(ErrCursorAlreadyOpen, "已打开"))
	}
	t, err := d.table(c.TableName)
	if err != nil {
		return errResult(err)
	}
	es, err := d.queryRows(t, c.Stmt)
	if err != nil {
		return errResult(err)
	}
	c.RowIDs = make([]int64, len(es))
	for i, en := range es {
		c.RowIDs[i] = en.RID
	}
	c.Open = true
	c.Pos = -1
	c.Status = NavBeforeFirst
	return &Result{OK: true, Cursor: d.info(c), Message: "opened"}
}

func (d *DumbEngine) fetch(name string, dir CursorDir, n int64, wantRow bool) *Result {
	c, ok := d.findCursor(name)
	if !ok {
		return errResult(dbErr(ErrCursorNotFound, "游标不存在"))
	}
	if !c.Open {
		return errResult(dbErr(ErrCursorNotOpen, "未 OPEN"))
	}
	t, err := d.table(c.TableName)
	if err != nil {
		return errResult(err)
	}
	nav := Navigate(len(c.RowIDs), c.Pos, dir, n)
	c.Pos = nav.Pos
	res := &Result{OK: true}
	if nav.Status == NavBeforeFirst || nav.Status == NavAfterLast {
		c.Status = nav.Status
		res.Message = BoundaryMessage(nav.Status, c.Pos, len(c.RowIDs))
		res.Cursor = d.info(c)
		return res
	}
	rid := c.RowIDs[nav.Pos]
	ch := t.rows[rid]
	if ch == nil || ch.Head == nil || ch.Head.Deleted {
		c.Status = NavRowGone
		res.Message = BoundaryMessage(NavRowGone, c.Pos, len(c.RowIDs))
		res.Cursor = d.info(c)
		return res
	}
	c.Status = NavRow
	if wantRow {
		vals, err := projectRowForTable(t, c.Stmt, ch.Head.Data)
		if err != nil {
			return errResult(err)
		}
		res.Columns = c.Columns
		res.Rows = [][]any{vals}
		res.Message = "fetched"
	} else {
		res.Message = "moved"
	}
	res.Cursor = d.info(c)
	return res
}

func (d *DumbEngine) close(name string) *Result {
	c, ok := d.findCursor(name)
	if !ok {
		return errResult(dbErr(ErrCursorNotFound, "游标不存在"))
	}
	c.Open = false
	c.Status = NavClosed
	delete(d.sess.cursors, name)
	delete(d.sess.holds, name)
	return okResult("closed")
}

func (d *DumbEngine) currentOf(cursorName, tableName string) (*DumbCursor, int64, error) {
	c, ok := d.findCursor(cursorName)
	if !ok {
		return nil, 0, dbErr(ErrCursorNotFound, "游标 %q 不存在", cursorName)
	}
	if !c.Open {
		return nil, 0, dbErr(ErrCursorNotOpen, "游标未打开")
	}
	if c.TableName != tableName {
		return nil, 0, dbErr(ErrUnknownTable, "游标基于其他表")
	}
	if c.Pos < 0 || c.Pos >= len(c.RowIDs) || c.Status != NavRow {
		return nil, 0, dbErr(ErrCursorNotOpen, "游标不在当前行")
	}
	t, err := d.table(c.TableName)
	if err != nil {
		return nil, 0, err
	}
	rid := c.RowIDs[c.Pos]
	ch := t.rows[rid]
	if ch == nil || ch.Head == nil || ch.Head.Deleted {
		return nil, 0, dbErr(ErrCursorRowDeleted, "游标当前行已被删除")
	}
	if c.Stmt.Where != nil {
		okMatch, err := evalWhereWith(c.Stmt.Where, ch.Head.Data, dumbResolve(t))
		if err != nil {
			return nil, 0, err
		}
		if !okMatch {
			return nil, 0, dbErr(ErrCursorRowNoLongerMatches, "当前行不再满足游标条件")
		}
	}
	return c, rid, nil
}

func (d *DumbEngine) info(c *DumbCursor) *CursorInfo {
	state := "declared"
	if c.Open {
		state = "open"
	} else if c.Status == NavClosed {
		state = "closed"
	}
	ci := &CursorInfo{
		Name: c.Name, State: state, Hold: c.Hold, ForUpdate: c.ForUpdate, Scroll: c.Scroll,
		Position: c.Pos, RowNumber: CursorRowNumber(c.Pos, len(c.RowIDs)), Total: len(c.RowIDs), Status: string(c.Status),
		Columns: c.Columns, Query: renderSelect(c.Stmt),
	}
	if c.Open && c.Pos >= 0 && c.Pos < len(c.RowIDs) {
		ci.RowID = c.RowIDs[c.Pos]
		if t, err := d.table(c.TableName); err == nil {
			if ch := t.rows[ci.RowID]; ch != nil && ch.Head != nil && !ch.Head.Deleted {
				if vals, err := projectRowForTable(t, c.Stmt, ch.Head.Data); err == nil {
					ci.CurrentRow = vals
				}
			} else {
				ci.Status = string(NavRowGone)
			}
		}
	}
	return ci
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

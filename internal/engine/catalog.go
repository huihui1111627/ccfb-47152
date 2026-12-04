package engine

import (
	"sort"
	"sync"
)

// Column is a resolved table column.
type Column struct {
	Name       string
	Type       ColType
	TypeName   string
	PK         bool
	NotNull    bool
	Unique     bool
	Default    any
	HasDefault bool
}

// RowVersion is one immutable-ish version of a row. We append a new version on
// every write and move RowChain.Head; undo walks the chain / restores heads.
type RowVersion struct {
	Tx      *Tx
	Data    []any
	Deleted bool
	Prev    *RowVersion
}

// RowChain is the version chain for one rowid.
type RowChain struct {
	RowID int64
	Head  *RowVersion
}

// idxEntry is one key value in an index and the sorted set of rowids carrying
// that key in the current head version.
type idxEntry struct {
	key    []any
	rowIDs []int64
}

// Index is a sorted secondary index (single or composite column). All mutation
// is guarded by Table.mu.
type Index struct {
	Name      string
	TableName string
	Cols      []int
	Unique    bool
	entries   []idxEntry
}

// Table is a relation: columns, rowid heap with version chains and indexes.
type Table struct {
	Name      string
	Cols      []*Column
	colByName map[string]*Column
	PKCol     int // index of INTEGER PRIMARY KEY rowid-alias column, or -1

	mu sync.RWMutex

	rows      map[int64]*RowChain
	nextRowID int64

	indexes    map[string]*Index
	indexOrder []*Index

	// uncommittedWrites counts row-change undo entries currently live in
	// active transactions (including the querying tx itself). When it is > 0
	// the planner uses full scans so MVCC visibility stays exact; indexes are
	// only used as candidate paths when every head is final.
	uncommittedWrites int
}

func newTable(name string, cols []*Column) *Table {
	t := &Table{
		Name:      name,
		Cols:      cols,
		colByName: make(map[string]*Column, len(cols)),
		PKCol:     -1,
		rows:      make(map[int64]*RowChain),
		indexes:   make(map[string]*Index),
	}
	for i, c := range cols {
		t.colByName[lowerASCII(c.Name)] = c
		if c.PK && c.Type == TypeInt {
			t.PKCol = i
		}
		_ = i
	}
	return t
}

func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func (t *Table) columnIndex(name string) (int, *Column, bool) {
	c, ok := t.colByName[lowerASCII(name)]
	if !ok {
		return -1, nil, false
	}
	for i, cc := range t.Cols {
		if cc == c {
			return i, c, true
		}
	}
	return -1, nil, false
}

// ---------- index operations (caller holds t.mu write lock) ----------

func (idx *Index) keyOf(data []any) []any {
	k := make([]any, len(idx.Cols))
	for i, ci := range idx.Cols {
		var v any
		if ci < len(data) {
			v = data[ci]
		}
		k[i] = v
	}
	return k
}

func tupleLess(a, b []any) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		c, ok := compareValues(a[i], b[i])
		if !ok {
			// Incomparable keys: fall back to type/string ordering.
			sa, sb := formatValue(a[i]), formatValue(b[i])
			if sa != sb {
				return sa < sb
			}
			continue
		}
		if c != 0 {
			return c < 0
		}
	}
	return len(a) < len(b)
}

func (idx *Index) findEntry(key []any) *idxEntry {
	lo, hi := 0, len(idx.entries)
	for lo < hi {
		mid := (lo + hi) / 2
		if tupleLess(idx.entries[mid].key, key) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(idx.entries) && tupleEqual(idx.entries[lo].key, key) {
		return &idx.entries[lo]
	}
	return nil
}

func tupleEqual(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] == nil || b[i] == nil {
			if a[i] != b[i] {
				return false
			}
			continue
		}
		if !valuesEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// addRow inserts rowID into the index entry for key. Returns false if a unique
// violation exists (another rowid already holds the key).
func (idx *Index) addRow(rowID int64, key []any) bool {
	if e := idx.findEntry(key); e != nil {
		if idx.Unique {
			for _, r := range e.rowIDs {
				if r != rowID {
					return false
				}
			}
		}
		pos := searchInt64(e.rowIDs, rowID)
		if pos >= len(e.rowIDs) || e.rowIDs[pos] != rowID {
			e.rowIDs = append(e.rowIDs, 0)
			copy(e.rowIDs[pos+1:], e.rowIDs[pos:])
			e.rowIDs[pos] = int64(rowID)
		}
		return true
	}
	e := idxEntry{key: append([]any(nil), key...), rowIDs: []int64{rowID}}
	pos := sort.Search(len(idx.entries), func(i int) bool {
		return !tupleLess(idx.entries[i].key, e.key)
	})
	idx.entries = append(idx.entries, idxEntry{})
	copy(idx.entries[pos+1:], idx.entries[pos:])
	idx.entries[pos] = e
	return true
}

// removeRow removes rowID from the entry identified by key.
func (idx *Index) removeRow(rowID int64, key []any) {
	e := idx.findEntry(key)
	if e == nil {
		return
	}
	pos := searchInt64(e.rowIDs, rowID)
	if pos < len(e.rowIDs) && e.rowIDs[pos] == rowID {
		e.rowIDs = append(e.rowIDs[:pos], e.rowIDs[pos+1:]...)
	}
	if len(e.rowIDs) == 0 {
		ek := e.key
		pos := sort.Search(len(idx.entries), func(i int) bool {
			return !tupleLess(idx.entries[i].key, ek)
		})
		if pos < len(idx.entries) && tupleEqual(idx.entries[pos].key, ek) {
			idx.entries = append(idx.entries[:pos], idx.entries[pos+1:]...)
		}
	}
}

// lookupEq returns all rowids with exactly key.
func (idx *Index) lookupEq(key []any) []int64 {
	e := idx.findEntry(key)
	if e == nil {
		return nil
	}
	out := append([]int64(nil), e.rowIDs...)
	return out
}

// lookupRange returns rowids whose key lies in [lo, hi]; a nil bound means
// unbounded on that side. For composite indexes only the first column range
// is applied by callers; here we compare full tuples with partial keys.
func (idx *Index) lookupRange(lo, hi []any) []int64 {
	var out []int64
	for _, e := range idx.entries {
		if lo != nil && tupleLess(e.key, lo) {
			continue
		}
		if hi != nil && tupleLess(hi, e.key) {
			continue
		}
		out = append(out, e.rowIDs...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// indexRow applies all indexes for a row version's data (additive).
func (t *Table) indexAddRow(rowID int64, data []any) error {
	for _, idx := range t.indexOrder {
		key := idx.keyOf(data)
		if !idx.addRow(rowID, key) {
			return &DBError{Code: ErrUniqueViolation, Msg: fmtUnique(idx, key)}
		}
	}
	return nil
}

func (t *Table) indexRemoveRow(rowID int64, data []any) {
	for _, idx := range t.indexOrder {
		idx.removeRow(rowID, idx.keyOf(data))
	}
}

// indexSwap moves a row's index membership from oldData to newData. Both may
// be nil (tombstone / absent). Caller holds t.mu write lock.
func (t *Table) indexSwap(rowID int64, oldData, newData []any) {
	for _, idx := range t.indexOrder {
		if oldData != nil {
			idx.removeRow(rowID, idx.keyOf(oldData))
		}
		if newData != nil {
			idx.addRow(rowID, idx.keyOf(newData)) // uniqueness re-checked by caller flow
		}
	}
}

// buildIndex populates a freshly created index from current head rows.
func (t *Table) buildIndex(idx *Index) error {
	for _, ch := range t.rows {
		v := ch.Head
		if v == nil || v.Deleted {
			continue
		}
		if !idx.addRow(ch.RowID, idx.keyOf(v.Data)) {
			return &DBError{Code: ErrUniqueViolation, Msg: fmtUnique(idx, idx.keyOf(v.Data))}
		}
	}
	return nil
}

func fmtUnique(idx *Index, key []any) string {
	parts := make([]string, len(key))
	for i, k := range key {
		parts[i] = formatValue(k)
	}
	return "唯一索引 " + idx.Name + " 冲突: (" + joinStrings(parts, ", ") + ")"
}

func joinStrings(a []string, sep string) string {
	out := ""
	for i, s := range a {
		if i > 0 {
			out += sep
		}
		out += s
	}
	return out
}

// snapshotRowIDs returns all rowids in ascending order (caller holds at least
// t.mu read lock or is in single-threaded test).
func (t *Table) sortedRowIDs() []int64 {
	ids := make([]int64, 0, len(t.rows))
	for id := range t.rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// visibleVersion returns the version visible to tx under read-committed rules:
// the tx's own latest version wins; otherwise the newest version created by a
// committed transaction. Caller holds t.mu read lock (or write lock).
func (ch *RowChain) visibleVersion(tx *Tx) *RowVersion {
	for v := ch.Head; v != nil; v = v.Prev {
		if tx != nil && v.Tx == tx {
			return v
		}
		if v.Tx != nil && v.Tx.state.Load() == txStateCommitted {
			return v
		}
	}
	return nil
}

// openCursorsOnTable counts open cursors (across all sessions) referencing t.
func (e *Engine) openCursorsOnTable(tableName string) int {
	n := 0
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, s := range e.sessions {
		s.mu.Lock()
		if s.tx != nil {
			for _, c := range s.tx.cursors {
				if c.Open && c.TableName == tableName {
					n++
				}
			}
		}
		for _, c := range s.holds {
			if c.Open && c.TableName == tableName {
				n++
			}
		}
		s.mu.Unlock()
	}
	return n
}

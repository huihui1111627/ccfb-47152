package engine

import (
	"sort"
)

type qrow struct {
	RID  int64
	Data []any
}

type queryResult struct {
	Table     *Table
	Entries   []qrow
	IndexUsed string
}

// executeQuery runs a SELECT-like query (used by SELECT statements and cursor
// OPEN). Read-committed visibility via version chains; ordering/limit applied.
func (e *Engine) executeQuery(tx *Tx, st *SelectStmt) (*queryResult, error) {
	t, err := e.tableLookup(st.Table)
	if err != nil {
		return nil, err
	}
	// A synthetic target query (UPDATE/DELETE ... WHERE) may carry no select
	// list; column validation is only needed for real SELECT/cursor queries.
	if len(st.Select) > 0 {
		if _, err := outputColumns(t, st); err != nil {
			return nil, err
		}
	}
	resolve := func(name string) int {
		idx, _, ok := t.columnIndex(name)
		if ok {
			return idx
		}
		return -1
	}

	t.mu.RLock()
	dirty := t.uncommittedWrites
	var ids []int64
	idxUsed := ""
	usedIndex := false
	if dirty == 0 && st.Where != nil {
		if cand, name, ok := planCandidatesLocked(t, st.Where); ok {
			ids, idxUsed, usedIndex = cand, name, true
		}
	}
	if !usedIndex {
		ids = t.sortedRowIDs()
	}
	entries := make([]qrow, 0, len(ids))
	for _, rid := range ids {
		ch := t.rows[rid]
		if ch == nil {
			continue
		}
		v := ch.visibleVersion(tx)
		if v == nil || v.Deleted {
			continue
		}
		if st.Where != nil {
			ok, err := evalWhereWith(st.Where, v.Data, resolve)
			if err != nil {
				t.mu.RUnlock()
				return nil, err
			}
			if !ok {
				continue
			}
		}
		entries = append(entries, qrow{RID: rid, Data: v.Data})
	}
	t.mu.RUnlock()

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
		sort.SliceStable(entries, func(i, j int) bool {
			for k, o := range st.Order {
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
	return &queryResult{Table: t, Entries: entries, IndexUsed: idxUsed}, nil
}

func boolToCmp(less bool) int {
	if less {
		return -1
	}
	return 1
}

// flattenConjuncts splits an AND tree into individual predicates.
func flattenConjuncts(e Expr) []Expr {
	if b, ok := e.(*BinExpr); ok && b.Op == "AND" {
		return append(flattenConjuncts(b.L), flattenConjuncts(b.R)...)
	}
	return []Expr{e}
}

// planCandidatesLocked picks an index whose predicates can produce a candidate
// rowid set. Caller holds t.mu read lock. It returns ok=false when no index is
// applicable (caller does a full scan). The candidate set is only a superset-ish
// hint when indexes are current (dirty==0 gate guarantees that); the full
// predicate is always re-evaluated on visible versions.
func planCandidatesLocked(t *Table, where Expr) ([]int64, string, bool) {
	conjs := flattenConjuncts(where)
	// Build a map of column -> comparison literal conditions.
	type cond struct {
		col  string
		op   string
		lit  any
		expr Expr
	}
	var conds []cond
	for _, c := range conjs {
		b, ok := c.(*BinExpr)
		if !ok {
			continue
		}
		if b.Op != "=" && b.Op != "<" && b.Op != ">" && b.Op != "<=" && b.Op != ">=" {
			continue
		}
		colExpr, litExpr, reversed := splitColLit(b.L, b.R)
		if colExpr == nil || litExpr == nil {
			continue
		}
		lit, ok := litExpr.(*LitExpr)
		if !ok {
			continue
		}
		op := b.Op
		if reversed {
			op = reverseCmp(op)
		}
		name := colExpr.Name
		if i := indexLastDot(name); i >= 0 {
			name = name[i+1:]
		}
		if _, _, ok := t.columnIndex(name); !ok {
			continue
		}
		conds = append(conds, cond{col: lowerASCII(name), op: op, lit: normalizeLiteral(lit.Val)})
	}

	bestIdx := -1
	bestCover := 0
	for ii, idx := range t.indexOrder {
		covered := 0
		fullyEq := true
		for ci, colIdx := range idx.Cols {
			colName := lowerASCII(t.Cols[colIdx].Name)
			var matched *cond
			for k := range conds {
				if conds[k].col == colName {
					matched = &conds[k]
					break
				}
			}
			if matched == nil || matched.op != "=" {
				fullyEq = false
				break
			}
			_ = ci
			covered++
		}
		if fullyEq && covered == len(idx.Cols) && covered > bestCover {
			bestIdx = ii
			bestCover = covered
		}
	}
	if bestIdx >= 0 {
		idx := t.indexOrder[bestIdx]
		key := make([]any, len(idx.Cols))
		for ci, colIdx := range idx.Cols {
			colName := lowerASCII(t.Cols[colIdx].Name)
			for k := range conds {
				if conds[k].col == colName && conds[k].op == "=" {
					key[ci] = conds[k].lit
					break
				}
			}
		}
		return idx.lookupEq(key), idx.Name, true
	}
	// Single-column range/equality on the first indexed column.
	for ii, idx := range t.indexOrder {
		if len(idx.Cols) != 1 {
			continue
		}
		colName := lowerASCII(t.Cols[idx.Cols[0]].Name)
		var lo, hi []any
		var loSet, hiSet bool
		for k := range conds {
			cd := conds[k]
			if cd.col != colName {
				continue
			}
			switch cd.op {
			case "=":
				return idx.lookupEq([]any{cd.lit}), idx.Name, true
			case ">":
				lo = []any{cd.lit}
				loSet = true // exclusive handled by predicate re-eval
			case ">=":
				lo = []any{cd.lit}
				loSet = true
			case "<":
				hi = []any{cd.lit}
				hiSet = true
			case "<=":
				hi = []any{cd.lit}
				hiSet = true
			}
		}
		if loSet || hiSet {
			var l, h []any
			if loSet {
				l = lo
			}
			if hiSet {
				h = hi
			}
			return idx.lookupRange(l, h), idx.Name, true
		}
		_ = ii
	}
	return nil, "", false
}

func splitColLit(l, r Expr) (*ColExpr, Expr, bool) {
	if c, ok := l.(*ColExpr); ok {
		return c, r, false
	}
	if c, ok := r.(*ColExpr); ok {
		return c, l, true
	}
	return nil, nil, false
}

func reverseCmp(op string) string {
	switch op {
	case "<":
		return ">"
	case ">":
		return "<"
	case "<=":
		return ">="
	case ">=":
		return "<="
	default:
		return op
	}
}

func indexLastDot(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return -1
}

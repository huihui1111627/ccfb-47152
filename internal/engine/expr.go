package engine

import (
	"fmt"
	"strings"
)

// evalExpr evaluates an expression against a full-table row (values aligned
// with Table.Cols). It is shared by the real engine and the dumb reference.
func evalExpr(e Expr, row []any) (any, error) {
	switch x := e.(type) {
	case *LitExpr:
		return x.Val, nil
	case *DefaultExpr:
		return nil, fmt.Errorf("DEFAULT 只能出现在 INSERT VALUES / SET 中")
	case *ColExpr:
		name := x.Name
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		idx := colIndexByName(name)
		if idx < 0 {
			return nil, dbErr(ErrUnknownColumn, "未知列 %q", x.Name)
		}
		if idx >= len(row) {
			return nil, dbErr(ErrUnknownColumn, "列 %q 在当前行中不存在", x.Name)
		}
		return row[idx], nil
	case *StarExpr:
		return nil, fmt.Errorf("* 只能用于 SELECT 列表")
	case *UnaryExpr:
		v, err := evalExpr(x.E, row)
		if err != nil {
			return nil, err
		}
		switch x.Op {
		case "-":
			return negNumeric(v)
		case "+":
			return v, nil
		case "NOT":
			if v == nil {
				return nil, nil
			}
			b, ok := v.(bool)
			if !ok {
				return nil, dbErr(ErrType, "NOT 要求布尔值, 实际 %T", v)
			}
			return !b, nil
		}
		return nil, dbErr(ErrUnsupported, "不支持的一元运算符 %s", x.Op)
	case *BinExpr:
		return evalBin(x, row)
	case *InExpr:
		v, err := evalExpr(x.E, row)
		if err != nil {
			return nil, err
		}
		var matched, unknown bool
		for _, le := range x.List {
			lv, err := evalExpr(le, row)
			if err != nil {
				return nil, err
			}
			if v == nil || lv == nil {
				unknown = true
				continue
			}
			if valuesEqual(v, lv) {
				matched = true
			}
		}
		if matched {
			return !x.Neg, nil
		}
		if unknown {
			return nil, nil
		}
		return x.Neg, nil
	case *IsNullExpr:
		v, err := evalExpr(x.E, row)
		if err != nil {
			return nil, err
		}
		isNull := v == nil
		if x.Neg {
			return !isNull, nil
		}
		return isNull, nil
	case *LikeExpr:
		v, err := evalExpr(x.E, row)
		if err != nil {
			return nil, err
		}
		pv, err := evalExpr(x.Pat, row)
		if err != nil {
			return nil, err
		}
		if v == nil || pv == nil {
			return nil, nil
		}
		ok := likeMatch(formatValue(v), formatValue(pv))
		if x.Neg {
			return !ok, nil
		}
		return ok, nil
	case *aliasExpr:
		return evalExpr(x.E, row)
	}
	return nil, dbErr(ErrUnsupported, "无法求值的表达式 %T", e)
}

// colIndexByName is a package-level fallback; the engine resolves columns with
// schema awareness. Expression evaluation inside a table always goes through
// evalExprRow which carries the column map; this wrapper keeps the shared
// evaluator usable from the reference with its own mapping by rewriting
// ColExpr? To avoid ambiguity we use a context-based evaluator below.
var colIndexByName = func(name string) int { return -1 }

type rowContext struct {
	colIndex func(name string) int
}

// evalRow evaluates with a schema-specific column resolver.
func evalRow(e Expr, row []any, resolve func(string) int) (any, error) {
	return evalExprCtx(e, row, resolve)
}

func evalExprCtx(e Expr, row []any, resolve func(string) int) (any, error) {
	switch x := e.(type) {
	case *ColExpr:
		name := x.Name
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		idx := resolve(name)
		if idx < 0 {
			return nil, dbErr(ErrUnknownColumn, "未知列 %q", x.Name)
		}
		if idx >= len(row) {
			return nil, dbErr(ErrUnknownColumn, "列 %q 在当前行中不存在", x.Name)
		}
		return row[idx], nil
	default:
		return evalExprCtxDeep(e, row, resolve)
	}
}

// evalExprCtxDeep evaluates all non-ColExpr nodes, delegating ColExpr to the
// context resolver.
func evalExprCtxDeep(e Expr, row []any, resolve func(string) int) (any, error) {
	switch x := e.(type) {
	case *LitExpr:
		return x.Val, nil
	case *DefaultExpr:
		return nil, fmt.Errorf("DEFAULT 只能出现在 INSERT VALUES / SET 中")
	case *StarExpr:
		return nil, fmt.Errorf("* 只能用于 SELECT 列表")
	case *ColExpr:
		return evalExprCtx(x, row, resolve)
	case *UnaryExpr:
		v, err := evalExprCtx(x.E, row, resolve)
		if err != nil {
			return nil, err
		}
		switch x.Op {
		case "-":
			return negNumeric(v)
		case "+":
			return v, nil
		case "NOT":
			if v == nil {
				return nil, nil
			}
			b, ok := v.(bool)
			if !ok {
				return nil, dbErr(ErrType, "NOT 要求布尔值, 实际 %T", v)
			}
			return !b, nil
		}
		return nil, dbErr(ErrUnsupported, "不支持的一元运算符 %s", x.Op)
	case *BinExpr:
		return evalBinCtx(x, row, resolve)
	case *InExpr:
		v, err := evalExprCtx(x.E, row, resolve)
		if err != nil {
			return nil, err
		}
		var matched, unknown bool
		for _, le := range x.List {
			lv, err := evalExprCtx(le, row, resolve)
			if err != nil {
				return nil, err
			}
			if v == nil || lv == nil {
				unknown = true
				continue
			}
			if valuesEqual(v, lv) {
				matched = true
			}
		}
		if matched {
			return !x.Neg, nil
		}
		if unknown {
			return nil, nil
		}
		return x.Neg, nil
	case *IsNullExpr:
		v, err := evalExprCtx(x.E, row, resolve)
		if err != nil {
			return nil, err
		}
		isNull := v == nil
		if x.Neg {
			return !isNull, nil
		}
		return isNull, nil
	case *LikeExpr:
		v, err := evalExprCtx(x.E, row, resolve)
		if err != nil {
			return nil, err
		}
		pv, err := evalExprCtx(x.Pat, row, resolve)
		if err != nil {
			return nil, err
		}
		if v == nil || pv == nil {
			return nil, nil
		}
		ok := likeMatch(formatValue(v), formatValue(pv))
		if x.Neg {
			return !ok, nil
		}
		return ok, nil
	case *aliasExpr:
		return evalExprCtx(x.E, row, resolve)
	}
	return nil, dbErr(ErrUnsupported, "无法求值的表达式 %T", e)
}

func evalBin(x *BinExpr, row []any) (any, error) {
	return evalBinCtx(x, row, colIndexByName)
}

func evalBinCtx(x *BinExpr, row []any, resolve func(string) int) (any, error) {
	switch x.Op {
	case "AND", "OR":
		// triValue: 1 = TRUE, 0 = FALSE, -1 = UNKNOWN (NULL)
		triValue := func(v any) int {
			tv := truthValue(v)
			if tv == nil {
				return -1
			}
			if *tv {
				return 1
			}
			return 0
		}
		lt, err := evalExprCtx(x.L, row, resolve)
		if err != nil {
			return nil, err
		}
		ltT := triValue(lt)
		if x.Op == "AND" {
			if ltT == 0 {
				return false, nil
			}
			rv, err := evalExprCtx(x.R, row, resolve)
			if err != nil {
				return nil, err
			}
			rtT := triValue(rv)
			if rtT == 0 {
				return false, nil
			}
			if ltT == -1 || rtT == -1 {
				return nil, nil
			}
			return true, nil
		}
		if ltT == 1 {
			return true, nil
		}
		rv, err := evalExprCtx(x.R, row, resolve)
		if err != nil {
			return nil, err
		}
		rtT := triValue(rv)
		if rtT == 1 {
			return true, nil
		}
		if ltT == -1 || rtT == -1 {
			return nil, nil
		}
		return false, nil
	case "=", "!=", "<", ">", "<=", ">=":
		lv, err := evalExprCtx(x.L, row, resolve)
		if err != nil {
			return nil, err
		}
		rv, err := evalExprCtx(x.R, row, resolve)
		if err != nil {
			return nil, err
		}
		if lv == nil || rv == nil {
			return nil, nil
		}
		c, ok := compareValues(lv, rv)
		if !ok {
			// Equality across incomparable types is simply false; ordering
			// across types is a type error.
			if x.Op == "=" || x.Op == "!=" {
				eq := valuesEqual(lv, rv)
				if x.Op == "!=" {
					return !eq, nil
				}
				return eq, nil
			}
			return nil, dbErr(ErrType, "无法比较 %v 和 %v", formatValue(lv), formatValue(rv))
		}
		switch x.Op {
		case "=":
			return c == 0, nil
		case "!=":
			return c != 0, nil
		case "<":
			return c < 0, nil
		case ">":
			return c > 0, nil
		case "<=":
			return c <= 0, nil
		case ">=":
			return c >= 0, nil
		}
	case "+", "-", "*", "/":
		lv, err := evalExprCtx(x.L, row, resolve)
		if err != nil {
			return nil, err
		}
		rv, err := evalExprCtx(x.R, row, resolve)
		if err != nil {
			return nil, err
		}
		return arith(x.Op, lv, rv)
	}
	return nil, dbErr(ErrUnsupported, "不支持的运算符 %s", x.Op)
}

// truthValue returns true/false for definite values and nil for UNKNOWN.
func truthValue(v any) *bool {
	if v == nil {
		return nil
	}
	switch b := v.(type) {
	case bool:
		return &b
	case int64:
		t := b != 0
		return &t
	case float64:
		t := b != 0
		return &t
	case string:
		t := b != ""
		return &t
	}
	t := true
	return &t
}

func isTruthy(v any) bool {
	tv := truthValue(v)
	return tv != nil && *tv
}

func negNumeric(v any) (any, error) {
	switch x := v.(type) {
	case int64:
		return -x, nil
	case float64:
		return -x, nil
	case nil:
		return nil, nil
	default:
		f, ok := toFloat(v)
		if !ok {
			return nil, dbErr(ErrType, "负号要求数值, 实际 %T", v)
		}
		return -f, nil
	}
}

func arith(op string, a, b any) (any, error) {
	if a == nil || b == nil {
		return nil, nil
	}
	ai, aInt := a.(int64)
	bi, bInt := b.(int64)
	if aInt && bInt {
		switch op {
		case "+":
			return ai + bi, nil
		case "-":
			return ai - bi, nil
		case "*":
			return ai * bi, nil
		case "/":
			if bi == 0 {
				return nil, dbErr(ErrType, "除以零")
			}
			return float64(ai) / float64(bi), nil
		}
	}
	af, ok1 := toFloat(a)
	bf, ok2 := toFloat(b)
	if !ok1 || !ok2 {
		return nil, dbErr(ErrType, "算术运算要求数值: %v %s %v", formatValue(a), op, formatValue(b))
	}
	switch op {
	case "+":
		return af + bf, nil
	case "-":
		return af - bf, nil
	case "*":
		return af * bf, nil
	case "/":
		if bf == 0 {
			return nil, dbErr(ErrType, "除以零")
		}
		return af / bf, nil
	}
	return nil, dbErr(ErrUnsupported, "算术运算符 %s", op)
}

// evalWhere evaluates a WHERE predicate.
func evalWhereWith(where Expr, row []any, resolve func(string) int) (bool, error) {
	v, err := evalExprCtx(where, row, resolve)
	if err != nil {
		return false, err
	}
	return isTruthy(v), nil
}

// ---------- projection / output columns ----------

// outputColumns resolves the result column descriptors of a SELECT.
func outputColumns(t *Table, st *SelectStmt) ([]ColInfo, error) {
	var cols []ColInfo
	resolve := func(name string) int {
		idx, _, ok := t.columnIndex(name)
		if ok {
			return idx
		}
		return -1
	}
	for _, item := range st.Select {
		switch x := item.(type) {
		case *StarExpr:
			for _, c := range t.Cols {
				cols = append(cols, ColInfo{Name: c.Name, Type: c.Type.Name()})
			}
		case *aliasExpr:
			if ce, ok := x.E.(*ColExpr); ok {
				name := ce.Name
				if i := strings.LastIndex(name, "."); i >= 0 {
					name = name[i+1:]
				}
				if resolve(name) < 0 {
					return nil, dbErr(ErrUnknownColumn, "未知列 %q", ce.Name)
				}
			}
			cols = append(cols, ColInfo{Name: x.Alias})
		case *ColExpr:
			name := x.Name
			if i := strings.LastIndex(name, "."); i >= 0 {
				name = name[i+1:]
			}
			idx := resolve(name)
			if idx < 0 {
				return nil, dbErr(ErrUnknownColumn, "未知列 %q", x.Name)
			}
			cols = append(cols, ColInfo{Name: t.Cols[idx].Name, Type: t.Cols[idx].Type.Name()})
		default:
			cols = append(cols, ColInfo{Name: "expr"})
		}
	}
	if len(cols) == 0 {
		return nil, dbErr(ErrParse, "SELECT 列表为空")
	}
	return cols, nil
}

// projectRowForTable projects a SELECT list against one row of t.
func projectRowForTable(t *Table, st *SelectStmt, data []any) ([]any, error) {
	resolve := func(name string) int {
		idx, _, ok := t.columnIndex(name)
		if ok {
			return idx
		}
		return -1
	}
	var vals []any
	for _, item := range st.Select {
		switch x := item.(type) {
		case *StarExpr:
			vals = append(vals, append([]any(nil), data...)...)
		case *aliasExpr:
			v, err := evalExprCtx(x.E, data, resolve)
			if err != nil {
				return nil, err
			}
			vals = append(vals, v)
		case *ColExpr:
			v, err := evalExprCtx(x, data, resolve)
			if err != nil {
				return nil, err
			}
			vals = append(vals, v)
		default:
			v, err := evalExprCtx(item, data, resolve)
			if err != nil {
				return nil, err
			}
			vals = append(vals, v)
		}
	}
	return vals, nil
}

// renderSelect produces a compact SQL-ish rendering for the UI.
func renderSelect(st *SelectStmt) string {
	var b strings.Builder
	b.WriteString("SELECT ")
	if st.Distinct {
		b.WriteString("DISTINCT ")
	}
	for i, it := range st.Select {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(renderExpr(it))
	}
	b.WriteString(" FROM ")
	b.WriteString(st.Table)
	if st.Where != nil {
		b.WriteString(" WHERE ")
		b.WriteString(renderExpr(st.Where))
	}
	for i, o := range st.Order {
		if i == 0 {
			b.WriteString(" ORDER BY ")
		} else {
			b.WriteString(", ")
		}
		b.WriteString(renderExpr(o.Col))
		if o.Desc {
			b.WriteString(" DESC")
		}
	}
	if st.Limit != nil {
		fmt.Fprintf(&b, " LIMIT %d", *st.Limit)
		if st.Offset > 0 {
			fmt.Fprintf(&b, " OFFSET %d", st.Offset)
		}
	}
	if st.ForUpdate {
		b.WriteString(" FOR UPDATE")
	}
	return b.String()
}

func renderExpr(e Expr) string {
	switch x := e.(type) {
	case *LitExpr:
		switch v := x.Val.(type) {
		case string:
			return "'" + strings.ReplaceAll(v, "'", "''") + "'"
		case nil:
			return "NULL"
		case bool:
			if v {
				return "TRUE"
			}
			return "FALSE"
		default:
			return formatValue(v)
		}
	case *ColExpr:
		return x.Name
	case *StarExpr:
		if x.Table != "" {
			return x.Table + ".*"
		}
		return "*"
	case *BinExpr:
		return "(" + renderExpr(x.L) + " " + x.Op + " " + renderExpr(x.R) + ")"
	case *UnaryExpr:
		return x.Op + renderExpr(x.E)
	case *InExpr:
		parts := make([]string, len(x.List))
		for i, l := range x.List {
			parts[i] = renderExpr(l)
		}
		neg := ""
		if x.Neg {
			neg = "NOT "
		}
		return renderExpr(x.E) + " " + neg + "IN (" + strings.Join(parts, ", ") + ")"
	case *IsNullExpr:
		neg := ""
		if x.Neg {
			neg = "NOT "
		}
		return renderExpr(x.E) + " " + neg + "IS NULL"
	case *LikeExpr:
		neg := ""
		if x.Neg {
			neg = "NOT "
		}
		return renderExpr(x.E) + " " + neg + "LIKE " + renderExpr(x.Pat)
	case *aliasExpr:
		return renderExpr(x.E) + " AS " + x.Alias
	case *DefaultExpr:
		return "DEFAULT"
	}
	return "?"
}

package engine

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Value is the logical value type stored in a row. We use Go's native types:
//   nil            -> SQL NULL
//   int64          -> INTEGER / BIGINT / INTEGER PRIMARY KEY (rowid alias)
//   float64        -> REAL / DOUBLE
//   string         -> TEXT / VARCHAR / DATE (dates are stored as YYYY-MM-DD)
//   bool           -> BOOLEAN
//
// Keeping a single dynamic type makes JSON encoding and the differential
// reference engine share exactly the same comparison/coercion rules.

// ColType is a declared column type category.
type ColType int

const (
	TypeAny ColType = iota
	TypeInt
	TypeReal
	TypeText
	TypeBool
)

func parseColType(s string) ColType {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "INT", "INTEGER", "BIGINT", "SMALLINT", "TINYINT":
		return TypeInt
	case "REAL", "DOUBLE", "DOUBLE PRECISION", "FLOAT", "NUMERIC", "DECIMAL":
		return TypeReal
	case "TEXT", "VARCHAR", "CHAR", "CHARACTER", "STRING", "CLOB", "DATE", "DATETIME", "TIMESTAMP":
		return TypeText
	case "BOOL", "BOOLEAN":
		return TypeBool
	default:
		return TypeAny
	}
}

func (t ColType) Name() string {
	switch t {
	case TypeInt:
		return "INTEGER"
	case TypeReal:
		return "REAL"
	case TypeText:
		return "TEXT"
	case TypeBool:
		return "BOOLEAN"
	default:
		return "ANY"
	}
}

// normalizeLiteral converts parser-produced literals into canonical values.
func normalizeLiteral(v any) any {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return x
	case string:
		return x
	case bool:
		return x
	case nil:
		return nil
	default:
		return fmt.Sprintf("%v", x)
	}
}

// coerceValue converts a literal/expression result into the column's declared
// type. The rules are deliberately lenient for numbers but strict about the
// fundamental kind.
func coerceValue(v any, t ColType) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t {
	case TypeInt:
		switch x := v.(type) {
		case int64:
			return x, nil
		case int:
			return int64(x), nil
		case float64:
			if math.Trunc(x) == x && !math.IsInf(x, 0) {
				return int64(x), nil
			}
			return nil, fmt.Errorf("cannot store non-integer %v in INTEGER column", x)
		case bool:
			if x {
				return int64(1), nil
			}
			return int64(0), nil
		case string:
			n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("cannot store text %q in INTEGER column", x)
			}
			return n, nil
		default:
			return nil, fmt.Errorf("cannot coerce %T to INTEGER", v)
		}
	case TypeReal:
		switch x := v.(type) {
		case float64:
			return x, nil
		case int64:
			return float64(x), nil
		case int:
			return float64(x), nil
		case bool:
			if x {
				return 1.0, nil
			}
			return 0.0, nil
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
			if err != nil {
				return nil, fmt.Errorf("cannot store text %q in REAL column", x)
			}
			return f, nil
		default:
			return nil, fmt.Errorf("cannot coerce %T to REAL", v)
		}
	case TypeText:
		switch x := v.(type) {
		case string:
			return x, nil
		case nil:
			return nil, nil
		default:
			return formatValue(v), nil
		}
	case TypeBool:
		switch x := v.(type) {
		case bool:
			return x, nil
		case int64:
			return x != 0, nil
		case float64:
			return x != 0, nil
		case string:
			switch strings.ToLower(strings.TrimSpace(x)) {
			case "true", "1", "yes", "y", "t":
				return true, nil
			case "false", "0", "no", "n", "f", "":
				return false, nil
			}
			return nil, fmt.Errorf("cannot store text %q in BOOLEAN column", x)
		default:
			return nil, fmt.Errorf("cannot coerce %T to BOOLEAN", v)
		}
	default:
		return v, nil
	}
}

func formatValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprintf("%v", x)
	}
}

// compareValues orders two values. Returns -1/0/1. The second return is false
// when the two values are not orderable/comparable (e.g. text vs number).
// NULL is treated as the smallest value for sorting purposes; equality with
// NULL is handled by IS NULL and yields "unknown" in predicates.
func compareValues(a, b any) (int, bool) {
	if a == nil || b == nil {
		switch {
		case a == nil && b == nil:
			return 0, true
		case a == nil:
			return -1, true
		default:
			return 1, true
		}
	}
	an, aNum := toFloat(a)
	bn, bNum := toFloat(b)
	if aNum && bNum {
		switch {
		case an < bn:
			return -1, true
		case an > bn:
			return 1, true
		default:
			return 0, true
		}
	}
	if aNum != bNum {
		return 0, false // numeric vs non-numeric
	}
	as, aStr := a.(string)
	bs, bStr := b.(string)
	if aStr && bStr {
		return strings.Compare(as, bs), true
	}
	ab, aBool := a.(bool)
	bb, bBool := b.(bool)
	if aBool && bBool {
		if ab == bb {
			return 0, true
		}
		if !ab {
			return -1, true
		}
		return 1, true
	}
	return 0, false
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case float64:
		return x, true
	case float32:
		return float64(x), true
	default:
		return 0, false
	}
}

// valuesEqual implements SQL equality for WHERE. NULL never equals anything
// (callers must use IsNull expressions). Incomparable types are not equal.
func valuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return false
	}
	if c, ok := compareValues(a, b); ok {
		return c == 0
	}
	return false
}

// likeMatch implements SQL LIKE with % and _ wildcards (case-sensitive).
func likeMatch(s, pattern string) bool {
	var sb strings.Builder
	sb.WriteByte('^')
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '%':
			sb.WriteString(".*")
		case '_':
			sb.WriteByte('.')
		case '\\':
			if i+1 < len(pattern) {
				sb.WriteString(regexpQuoteByte(pattern[i+1]))
				i++
			}
		default:
			sb.WriteString(regexpQuoteByte(pattern[i]))
		}
	}
	sb.WriteByte('$')
	return matchRegexp(sb.String(), s)
}

func regexpQuoteByte(b byte) string {
	switch b {
	case '.', '+', '*', '?', '(', ')', '[', ']', '{', '}', '^', '$', '|':
		return "\\" + string(b)
	default:
		return string(b)
	}
}

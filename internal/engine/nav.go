package engine

import "fmt"

// Cursor navigation is a pure function over (total rows, current index,
// direction, offset). The storage layer resolves the row at the target index
// afterwards and may downgrade a "row" target to "row_gone".
//
// Position convention (visible to callers and the web UI):
//
//	Pos = -1  -> positioned BEFORE the first row (no current row)
//	Pos = 0..n-1 -> positioned on RowIDs[Pos] (current row)
//	Pos = n   -> positioned AFTER the last row (no current row)
//
// Every FETCH/MOVE returns exactly one destination position. Out-of-range
// jumps are CLAMPED to -1 or n and the status tells the caller where it
// stopped; the requested raw target is also reported.

type NavStatus string

const (
	NavRow         NavStatus = "row"          // target index has a (visible) row
	NavBeforeFirst NavStatus = "before_first" // clamped to Pos=-1
	NavAfterLast   NavStatus = "after_last"   // clamped to Pos=n
	NavRowGone     NavStatus = "row_gone"     // target row was deleted/invisible
	NavClosed      NavStatus = "closed"
)

type NavResult struct {
	Pos        int       `json:"position"`
	Status     NavStatus `json:"status"`
	RawTarget  int       `json:"raw_target"`
	RequestedN int64     `json:"requested_n"`
}

// Navigate computes the destination. n is the number of entries in the cursor
// result sequence.
func Navigate(n, pos int, dir CursorDir, rel int64) NavResult {
	var raw int
	switch dir {
	case DirNext:
		raw = pos + 1
	case DirPrior:
		raw = pos - 1
	case DirFirst:
		raw = 0
	case DirLast:
		raw = n - 1
	case DirAbs:
		switch {
		case rel > 0:
			raw = int(rel) - 1 // ABSOLUTE 1 == first row index 0
		case rel == 0:
			raw = -1 // ABSOLUTE 0 == before first
		default:
			raw = n + int(rel) // ABSOLUTE -1 == last
		}
	case DirRel:
		raw = pos + int(rel)
	}
	res := NavResult{RawTarget: raw, RequestedN: rel}
	switch {
	case raw < -1:
		res.Pos = -1
		res.Status = NavBeforeFirst
	case raw >= n:
		// raw == n is the legitimate "after last" slot; raw > n overshoots.
		res.Pos = n
		res.Status = NavAfterLast
	case raw == -1:
		res.Pos = -1
		res.Status = NavBeforeFirst
	default:
		res.Pos = raw
		res.Status = NavRow
	}
	// Empty result set: FIRST/Next land on the after-last slot 0; PRIOR/ABS 0
	// land before-first. The rules above already produce that.
	return res
}

// RowNumber returns the human-facing 1-based row number for a current row at
// index pos (0-based). It returns 0 when positioned before the first row.
func RowNumber(pos int) int {
	if pos >= 0 {
		return pos + 1
	}
	return 0
}

// CursorRowNumber is the display row number considering the result length:
// a current row at index pos is pos+1; the after-last slot pos==total is
// displayed as total (the last row number); before-first is 0.
func CursorRowNumber(pos, total int) int {
	switch {
	case pos < 0:
		return 0
	case pos >= total:
		return total
	default:
		return pos + 1
	}
}

// BoundaryMessage gives the explicit Chinese explanation for a non-row status.
func BoundaryMessage(status NavStatus, pos, total int) string {
	switch status {
	case NavBeforeFirst:
		return fmt.Sprintf("游标已停在结果集第一行之前 (位置 0/%d), 没有当前行; 再执行 FETCH NEXT 可取第一行", total)
	case NavAfterLast:
		return fmt.Sprintf("游标已停在结果集最后一行之后 (位置 %d/%d), 没有当前行; 再执行 FETCH PRIOR 可取最后一行", total, total)
	case NavRowGone:
		return "游标目标行已被删除或对当前事务不可见 (row_gone), 位置保持不变; 可用 FETCH NEXT/PRIOR 移动"
	default:
		return ""
	}
}

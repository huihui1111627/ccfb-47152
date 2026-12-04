package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// sqlRunner is the common surface the differential harness uses for both the
// real engine session and the dumb copy-based oracle.
type sqlRunner interface {
	ExecSQL(ctx context.Context, sql string) *Result
}

type realRunner struct {
	e *Engine
	s *Session
}

func (r *realRunner) ExecSQL(ctx context.Context, sql string) *Result {
	return r.e.ExecSQL(ctx, r.s, sql)
}

type dumbRunner struct {
	d *DumbEngine
}

func (r *dumbRunner) ExecSQL(ctx context.Context, sql string) *Result {
	return r.d.ExecSQL(ctx, sql)
}

// normCursor is the semantic subset of CursorInfo compared statement by
// statement. Timing/message/query rendering are intentionally excluded.
type normCursor struct {
	Name       string
	State      string
	Hold       bool
	ForUpdate  bool
	Scroll     bool
	Position   int
	RowNumber  int
	Total      int
	Status     string
	RowID      int64
	Columns    []string
	CurrentRow []any
}

type normResult struct {
	OK       bool
	Code     string
	Columns  []string
	Rows     [][]any
	Affected int64
	Cursor   *normCursor
}

func canonValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return x
	case bool:
		return x
	case string:
		return x
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = canonValue(e)
		}
		return out
	default:
		return formatValue(v)
	}
}

func normalizeResult(r *Result) normResult {
	nr := normResult{OK: r.OK, Code: r.Code, Affected: r.Affected}
	for _, c := range r.Columns {
		nr.Columns = append(nr.Columns, c.Name)
	}
	for _, row := range r.Rows {
		cr := make([]any, len(row))
		for i, v := range row {
			cr[i] = canonValue(v)
		}
		nr.Rows = append(nr.Rows, cr)
	}
	if r.Cursor != nil {
		nc := &normCursor{
			Name: r.Cursor.Name, State: r.Cursor.State, Hold: r.Cursor.Hold,
			ForUpdate: r.Cursor.ForUpdate, Scroll: r.Cursor.Scroll,
			Position: r.Cursor.Position, RowNumber: r.Cursor.RowNumber, Total: r.Cursor.Total,
			Status: r.Cursor.Status, RowID: r.Cursor.RowID,
		}
		for _, c := range r.Cursor.Columns {
			nc.Columns = append(nc.Columns, c.Name)
		}
		if r.Cursor.CurrentRow != nil {
			nc.CurrentRow = canonValue(r.Cursor.CurrentRow).([]any)
		}
		nr.Cursor = nc
	}
	return nr
}

func resultsEqual(a, b *Result) bool {
	return reflect.DeepEqual(normalizeResult(a), normalizeResult(b))
}

// semanticDiff returns a compact description of the first semantic difference.
func semanticDiff(a, b normResult) string {
	var out []string
	if a.OK != b.OK {
		out = append(out, fmt.Sprintf("OK real=%v dumb=%v", a.OK, b.OK))
	}
	if a.Code != b.Code {
		out = append(out, fmt.Sprintf("Code real=%q dumb=%q", a.Code, b.Code))
	}
	if !reflect.DeepEqual(a.Columns, b.Columns) {
		out = append(out, fmt.Sprintf("Columns real=%v dumb=%v", a.Columns, b.Columns))
	}
	if a.Affected != b.Affected {
		out = append(out, fmt.Sprintf("Affected real=%d dumb=%d", a.Affected, b.Affected))
	}
	if a.Cursor == nil || b.Cursor == nil {
		if (a.Cursor == nil) != (b.Cursor == nil) {
			out = append(out, fmt.Sprintf("Cursor presence real=%v dumb=%v", a.Cursor != nil, b.Cursor != nil))
		}
	} else if !reflect.DeepEqual(a.Cursor, b.Cursor) {
		ca, cb := a.Cursor, b.Cursor
		if ca.Position != cb.Position || ca.Status != cb.Status || ca.RowNumber != cb.RowNumber || ca.Total != cb.Total || ca.RowID != cb.RowID {
			out = append(out, fmt.Sprintf("Cursor nav real={pos:%d row:%d total:%d status:%s rid:%d} dumb={pos:%d row:%d total:%d status:%s rid:%d}",
				ca.Position, ca.RowNumber, ca.Total, ca.Status, ca.RowID, cb.Position, cb.RowNumber, cb.Total, cb.Status, cb.RowID))
		}
		if !reflect.DeepEqual(ca.CurrentRow, cb.CurrentRow) {
			out = append(out, fmt.Sprintf("Cursor current row real=%v dumb=%v", ca.CurrentRow, cb.CurrentRow))
		}
		if ca.Name != cb.Name || ca.State != cb.State || ca.Hold != cb.Hold || ca.ForUpdate != cb.ForUpdate {
			out = append(out, fmt.Sprintf("Cursor meta real=%+v dumb=%+v", ca, cb))
		}
	}
	if len(a.Rows) != len(b.Rows) {
		out = append(out, fmt.Sprintf("Row count real=%d dumb=%d", len(a.Rows), len(b.Rows)))
	}
	for i := 0; i < len(a.Rows) && i < len(b.Rows); i++ {
		if !reflect.DeepEqual(a.Rows[i], b.Rows[i]) {
			out = append(out, fmt.Sprintf("row[%d] real=%v dumb=%v", i, a.Rows[i], b.Rows[i]))
			break
		}
	}
	if len(out) == 0 {
		return "normalized results deeply equal (unexpected)"
	}
	return strings.Join(out, "\n  ")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "<json error: " + err.Error() + ">"
	}
	return string(b)
}

// runDifferential executes one generated script against both engines and
// compares every statement result.
func runDifferential(t *testing.T, seed int64, ships, steps int, idBase int64) {
	t.Helper()
	ctx := context.Background()
	setup, script := GenerateScript(GenConfig{Seed: seed, Ships: ships, Steps: steps, IDBase: idBase})

	e := NewEngine(WithLockTimeout(5_000_000_000))
	rs := e.CreateSession()
	real := &realRunner{e: e, s: rs}
	dumb := NewDumbEngine()
	dbr := &dumbRunner{d: dumb}

	if r := real.ExecSQL(ctx, setup); !r.OK {
		t.Fatalf("真实引擎建库失败: %s\n%+v", r.Error, r)
	}
	if r := dbr.ExecSQL(ctx, setup); !r.OK {
		t.Fatalf("笨办法参照建库失败: %s", r.Error)
	}

	for i, sql := range script {
		r1 := real.ExecSQL(ctx, sql)
		r2 := dbr.ExecSQL(ctx, sql)
		if !resultsEqual(r1, r2) {
			t.Fatalf("第 %d 条语句结果不一致 (seed=%d)\nSQL: %s\n差异:\n  %s\n\n--- 真实引擎 ---\n%s\n\n--- 笨办法参照 ---\n%s",
				i, seed, sql, semanticDiff(normalizeResult(r1), normalizeResult(r2)),
				mustJSON(t, normalizeResult(r1)), mustJSON(t, normalizeResult(r2)))
		}
	}

	// Final full-table dump comparison.
	dump := "SELECT ship_id,name,imo,owner,flag,port,cert_expiry,tonnage,status FROM ships ORDER BY ship_id"
	r1 := real.ExecSQL(ctx, dump)
	r2 := dbr.ExecSQL(ctx, dump)
	if !resultsEqual(r1, r2) {
		t.Fatalf("最终全表对照不一致 (seed=%d)\nREAL: %s\nDUMB: %s", seed, mustJSON(t, r1), mustJSON(t, r2))
	}
}

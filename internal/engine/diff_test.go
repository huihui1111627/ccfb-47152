package engine

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
)

// TestDifferentialRandom runs fixed-seed random ship-registry scripts through
// the real engine and the dumb full-copy reference and compares every
// statement's result (status code, columns, rows, affected count, cursor
// position/status/current row).
func TestDifferentialRandom(t *testing.T) {
	seeds := []int64{1, 2, 3, 4, 5, 7, 11, 42, 2026, 99, 123456}
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("random_seed_%d", seed), func(t *testing.T) {
			runDifferential(t, seed, 80, 260, 1000)
		})
	}
}

// TestDifferentialLargeBatch uses more ships and longer scripts.
func TestDifferentialLargeBatch(t *testing.T) {
	runDifferential(t, 20261205, 300, 500, 100000)
}

// TestDifferentialSavepointHeavy builds thousands of savepoints with random
// rollback/release patterns and checks the oracle statement by statement.
func TestDifferentialSavepointHeavy(t *testing.T) {
	ctx := context.Background()
	e := NewEngine(WithLockTimeout(5_000_000_000))
	rs := e.CreateSession()
	real := &realRunner{e: e, s: rs}
	dumb := NewDumbEngine()
	dbr := &dumbRunner{d: dumb}

	setup := ShipSetupSQL(rand.New(rand.NewSource(31)), 60)
	if r := real.ExecSQL(ctx, setup); !r.OK {
		t.Fatalf("real setup: %s", r.Error)
	}
	if r := dbr.ExecSQL(ctx, setup); !r.OK {
		t.Fatalf("dumb setup: %s", r.Error)
	}

	var script []string
	script = append(script, "BEGIN")
	const N = 1500
	// Interleave a renewal update after every few savepoints so rollback has
	// real work to undo.
	for i := 0; i < N; i++ {
		script = append(script, fmt.Sprintf("SAVEPOINT sp_%d", i))
		if i%7 == 0 {
			id := 1 + (i % 60)
			script = append(script, fmt.Sprintf("UPDATE ships SET cert_expiry = '2027-06-01' WHERE ship_id = %d", id))
		}
		if i%13 == 0 && i > 0 {
			// Roll back to an early-ish savepoint; this pops frames above it.
			j := i / 3
			script = append(script, fmt.Sprintf("ROLLBACK TO SAVEPOINT sp_%d", j))
		}
		if i%17 == 0 && i > 20 {
			j := i - 20
			script = append(script, fmt.Sprintf("RELEASE SAVEPOINT sp_%d", j))
		}
	}
	script = append(script, "ROLLBACK")

	for i, sql := range script {
		r1 := real.ExecSQL(ctx, sql)
		r2 := dbr.ExecSQL(ctx, sql)
		if !resultsEqual(r1, r2) {
			t.Fatalf("savepoint-heavy mismatch at %d\nSQL: %s\nREAL: %s\nDUMB: %s",
				i, sql, mustJSON(t, normalizeResult(r1)), mustJSON(t, normalizeResult(r2)))
		}
	}
}

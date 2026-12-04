package engine

import (
	"errors"
	"fmt"
)

// Stable error codes surfaced in Result.Code and used by the differential
// test to compare the real engine against the dumb reference.
const (
	ErrParse                    = "PARSE_ERROR"
	ErrUnknownTable             = "UNKNOWN_TABLE"
	ErrUnknownColumn            = "UNKNOWN_COLUMN"
	ErrUnknownIndex             = "UNKNOWN_INDEX"
	ErrTableExists              = "TABLE_EXISTS"
	ErrIndexExists              = "INDEX_EXISTS"
	ErrPKViolation              = "PRIMARY_KEY_VIOLATION"
	ErrUniqueViolation          = "UNIQUE_VIOLATION"
	ErrNotNull                  = "NOT_NULL_VIOLATION"
	ErrType                     = "TYPE_MISMATCH"
	ErrSavepointNotFound        = "SAVEPOINT_NOT_FOUND"
	ErrCursorNotFound           = "CURSOR_NOT_FOUND"
	ErrCursorAlreadyOpen        = "CURSOR_ALREADY_OPEN"
	ErrCursorNotOpen            = "CURSOR_NOT_OPEN"
	ErrCursorRowDeleted         = "CURSOR_ROW_DELETED"
	ErrCursorRowNoLongerMatches = "CURSOR_ROW_NO_LONGER_MATCHES"
	ErrCursorClosed             = "CURSOR_CLOSED"
	ErrLockTimeout              = "LOCK_TIMEOUT"
	ErrDeadlock                 = "DEADLOCK"
	ErrTableHasCursors          = "TABLE_HAS_OPEN_CURSORS"
	ErrHoldForUpdate            = "HOLD_FOR_UPDATE_NOT_SUPPORTED"
	ErrUnsupported              = "UNSUPPORTED"
	ErrInternal                 = "INTERNAL"
)

// DBError is a user-visible engine error with a stable machine code.
type DBError struct {
	Code string
	Msg  string
}

func (e *DBError) Error() string { return "[" + e.Code + "] " + e.Msg }

func dbErr(code, format string, args ...any) *DBError {
	return &DBError{Code: code, Msg: fmt.Sprintf(format, args...)}
}

func msgErr(code, msg string) *DBError {
	return &DBError{Code: code, Msg: msg}
}

func asDBError(err error) *DBError {
	if err == nil {
		return nil
	}
	var de *DBError
	if errors.As(err, &de) {
		return de
	}
	var pe *parseError
	if errors.As(err, &pe) {
		return &DBError{Code: ErrParse, Msg: pe.Error()}
	}
	return &DBError{Code: ErrInternal, Msg: err.Error()}
}

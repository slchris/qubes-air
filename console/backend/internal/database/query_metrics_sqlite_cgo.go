//go:build cgo

package database

import (
	"errors"

	sqlite3 "github.com/mattn/go-sqlite3"
)

func classifySQLiteError(err error) (busy, lockWait bool) {
	if err == nil {
		return false, false
	}
	var se sqlite3.Error
	if !errors.As(err, &se) {
		return false, false
	}
	switch se.Code {
	case sqlite3.ErrBusy:
		return true, true
	case sqlite3.ErrLocked:
		return false, true
	default:
		return false, false
	}
}

func isRetryableLockError(err error) bool {
	var se sqlite3.Error
	if !errors.As(err, &se) {
		return false
	}
	return se.Code == sqlite3.ErrBusy && se.ExtendedCode != sqlite3.ErrBusySnapshot
}

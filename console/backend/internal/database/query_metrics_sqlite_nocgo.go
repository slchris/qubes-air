//go:build !cgo

package database

// Without cgo the mattn/go-sqlite3 stub registers the driver but every Open
// fails before producing a sqlite3.Error, so no lock retry classification is
// possible or needed. Keeping these stubs here lets the agent binary, which
// transitively imports this package, keep building with CGO_ENABLED=0.
func classifySQLiteError(error) (busy, lockWait bool) {
	return false, false
}

func isRetryableLockError(error) bool {
	return false
}

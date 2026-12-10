//go:build !cgo

package groupcommit

// sqliteBusy always reports false without cgo. go-sqlite3 defines its Error type and codes only in
// cgo builds, and its no-cgo stub driver fails every Open, so no SQLite error can reach this check.
func sqliteBusy(error) bool {
	return false
}

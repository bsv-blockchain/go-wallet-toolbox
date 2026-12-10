//go:build cgo

package groupcommit

import (
	"errors"

	"github.com/mattn/go-sqlite3"
)

// sqliteBusy reports a SQLite "database is locked" / "database table is locked" error.
func sqliteBusy(err error) bool {
	var sqliteErr sqlite3.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	return sqliteErr.Code == sqlite3.ErrBusy || sqliteErr.Code == sqlite3.ErrLocked
}

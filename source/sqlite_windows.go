package main

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var sqliteDLL = systemDLL("winsqlite3.dll")

// Keep the Win32 calls used for each row off the general procedure cache.
var (
	sqlPrepare = sqliteDLL.NewProc("sqlite3_prepare_v2")
	sqlStep    = sqliteDLL.NewProc("sqlite3_step")
	sqlBindInt = sqliteDLL.NewProc("sqlite3_bind_int64")
	sqlBindStr = sqliteDLL.NewProc("sqlite3_bind_text")
	sqlReset   = sqliteDLL.NewProc("sqlite3_reset")
	sqlClear   = sqliteDLL.NewProc("sqlite3_clear_bindings")
	sqlText    = sqliteDLL.NewProc("sqlite3_column_text")
	sqlBytes   = sqliteDLL.NewProc("sqlite3_column_bytes")
	sqlInt     = sqliteDLL.NewProc("sqlite3_column_int64")
)

type sqliteError struct {
	code uintptr
	text string
}

func (e sqliteError) Error() string { return fmt.Sprintf("SQLite %d: %s", e.code, e.text) }

type sqliteDB struct {
	handle uintptr
	stmts  map[string]sqliteRow
}

type sqliteRow uintptr

func openSQLite(path string, writable bool) (*sqliteDB, error) {
	flags := uintptr(1) // SQLITE_OPEN_READONLY
	if writable {
		flags = 2 | 4 // SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE
	}
	name, err := syscall.BytePtrFromString(path)
	if err != nil {
		return nil, err
	}
	var handle uintptr
	code := call(sqliteDLL, "sqlite3_open_v2", uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&handle)), flags, 0)
	db := &sqliteDB{handle: handle, stmts: make(map[string]sqliteRow)}
	if code != 0 {
		err = db.failure(code)
		db.close()
		return nil, err
	}
	call(sqliteDLL, "sqlite3_busy_timeout", handle, 1500)
	if err = db.exec("PRAGMA cache_size=-1536; PRAGMA temp_store=FILE;"); err != nil {
		db.close()
		return nil, err
	}
	return db, nil
}

func (db *sqliteDB) close() {
	for _, row := range db.stmts {
		call(sqliteDLL, "sqlite3_finalize", uintptr(row))
	}
	if db.handle != 0 {
		call(sqliteDLL, "sqlite3_close", db.handle)
	}
}

func (db *sqliteDB) failure(code uintptr) error {
	if code == 9 { // SQLITE_INTERRUPT
		return errCanceled
	}
	message := "database unavailable"
	if db.handle != 0 {
		p := call(sqliteDLL, "sqlite3_errmsg", db.handle)
		if p != 0 {
			n := call(systemCRT, "strlen", p)
			message = string(unsafe.Slice((*byte)(unsafe.Pointer(p)), int(n)))
		}
	}
	return sqliteError{code, message}
}

var systemCRT = systemDLL("msvcrt.dll")

func (db *sqliteDB) exec(sql string) error {
	p, _ := syscall.BytePtrFromString(sql)
	code := call(sqliteDLL, "sqlite3_exec", db.handle, uintptr(unsafe.Pointer(p)), 0, 0, 0)
	if code != 0 {
		return db.failure(code)
	}
	return nil
}

func (db *sqliteDB) transaction(fn func() error) error {
	if err := db.exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer db.exec("ROLLBACK") // also covers a failed commit
	if err := fn(); err != nil {
		return err
	}
	return db.exec("COMMIT")
}

func (db *sqliteDB) rows(sql string, visit func(sqliteRow) bool, args ...any) error {
	row, ok := db.stmts[sql]
	if !ok {
		p, _ := syscall.BytePtrFromString(sql)
		code, _, _ := sqlPrepare.Call(db.handle, uintptr(unsafe.Pointer(p)), ^uintptr(0),
			uintptr(unsafe.Pointer(&row)), 0)
		if code != 0 {
			return db.failure(code)
		}
		db.stmts[sql] = row
	}
	defer func() {
		sqlReset.Call(uintptr(row))
		sqlClear.Call(uintptr(row))
	}()
	for i, arg := range args {
		var code uintptr
		switch v := arg.(type) {
		case string:
			// SQLITE_TRANSIENT makes SQLite copy the bytes before returning.
			var empty byte
			p := unsafe.StringData(v)
			if p == nil {
				p = &empty
			}
			code, _, _ = sqlBindStr.Call(uintptr(row), uintptr(i+1), uintptr(unsafe.Pointer(p)), uintptr(len(v)), ^uintptr(0))
			runtime.KeepAlive(v)
		case int64:
			code, _, _ = sqlBindInt.Call(uintptr(row), uintptr(i+1), uintptr(v))
		default:
			panic("invalid SQLite argument type")
		}
		if code != 0 {
			return db.failure(code)
		}
	}
	for {
		code, _, _ := sqlStep.Call(uintptr(row))
		switch code {
		case 100: // SQLITE_ROW
			if visit != nil && !visit(row) {
				return nil
			}
		case 101: // SQLITE_DONE
			return nil
		default:
			return db.failure(code)
		}
	}
}

func (row sqliteRow) text(column int) string {
	p, _, _ := sqlText.Call(uintptr(row), uintptr(column))
	n, _, _ := sqlBytes.Call(uintptr(row), uintptr(column))
	if p == 0 || n == 0 {
		return ""
	}
	return string(unsafe.Slice((*byte)(unsafe.Pointer(p)), int(n)))
}

func (row sqliteRow) integer(column int) int64 {
	value, _, _ := sqlInt.Call(uintptr(row), uintptr(column))
	return int64(value)
}

var sqliteProgressHandlers sync.Map
var sqliteProgress = syscall.NewCallback(func(handle uintptr) uintptr {
	if cancel, ok := sqliteProgressHandlers.Load(handle); ok && cancel.(func() bool)() {
		return 1
	}
	return 0
})

func (db *sqliteDB) interruptible(cancel func() bool) func() {
	sqliteProgressHandlers.Store(db.handle, cancel)
	call(sqliteDLL, "sqlite3_progress_handler", db.handle, 8192, sqliteProgress, db.handle)
	return func() {
		call(sqliteDLL, "sqlite3_progress_handler", db.handle, 0, 0, 0)
		sqliteProgressHandlers.Delete(db.handle)
	}
}

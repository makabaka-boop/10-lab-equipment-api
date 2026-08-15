package main

import (
	"database/sql"
	"testing"
	"time"
)

// sqlOpen opens a SQLite database with the same pragmas as the production app.
func sqlOpen(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
}

// newAppWithDB builds an app backed by the given db file path.
func newAppWithDB(path string) (*app, error) {
	db, err := sqlOpen(path)
	if err != nil {
		return nil, err
	}
	a := &app{db: db}
	return a, a.migrate()
}

// todayPlus returns a date string offset by days from the server's today.
func todayPlus(days int) string {
	return time.Now().AddDate(0, 0, days).Format(dateLayout)
}

// newTestApp constructs an app backed by a temp SQLite file database.
func newTestApp(t *testing.T) *app {
	t.Helper()
	a, err := newAppWithDB(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.Close() })
	return a
}

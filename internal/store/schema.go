// Package store defines the SQLite schema and embedded migrations.
package store

import (
	"embed"
	"io/fs"
	"sort"
)

//go:embed schema.sql
var Schema string

//go:embed all:migrations
var Migrations embed.FS

func migrationNames(files fs.FS) []string {
	names, _ := fs.Glob(files, "migrations/*.sql")
	sort.Strings(names)
	return names
}

// ExpectedVersion is the base schema version plus the embedded migration count.
func ExpectedVersion() int { return expectedVersion(Migrations) }

func expectedVersion(files fs.FS) int { return 1 + len(migrationNames(files)) }

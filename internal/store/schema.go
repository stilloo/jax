// Package store defines the SQLite schema and embedded migrations.
package store

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
)

//go:embed schema.sql
var Schema string

//go:embed all:migrations
var embeddedMigrations embed.FS

// Migrations is the filesystem used by the loader, defaulting to embedded files.
var Migrations fs.FS = embeddedMigrations

func migrationNames(files fs.FS) ([]string, error) {
	names, err := fs.Glob(files, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for i, name := range names {
		if want := fmt.Sprintf("migrations/%03d.sql", i+1); name != want {
			return names, fmt.Errorf("invalid migration %s: expected contiguous NNN.sql from 001 (next %s)", name, want)
		}
	}
	return names, nil
}

// ExpectedVersion is the base schema version plus the embedded migration count.
func ExpectedVersion() int { return expectedVersion(Migrations) }

func expectedVersion(files fs.FS) int {
	names, _ := migrationNames(files)
	return 1 + len(names)
}

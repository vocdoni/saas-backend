// Package migrations handles MongoDB migrations
package migrations

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

// MigrationFunc represents a migration function
type MigrationFunc func(ctx context.Context, database *mongo.Database) error

// Migration represents a single migration
type Migration struct {
	Version int
	Name    string
	Up      MigrationFunc
	Down    MigrationFunc
	// Breaking marks a migration that removes or rewrites data older binaries use (AddBreakingMigration).
	Breaking bool
}

// Compat returns the compat version a database has once m is applied: its own version when
// breaking, 0 otherwise.
func (m Migration) Compat() int {
	if m.Breaking {
		return m.Version
	}
	return 0
}

// Global registry for migrations
var migrationRegistry = make(map[int]Migration)

// AddMigration registers an additive migration: binaries that don't know it keep running on a
// database it changed. One that removes or rewrites what they read or write must use
// AddBreakingMigration instead (AGENTS.md, "Migrations").
func AddMigration(version int, name string, up, down MigrationFunc) {
	migrationRegistry[version] = Migration{Version: version, Name: name, Up: up, Down: down}
}

// AddBreakingMigration registers a migration that raises the database's compat version to its
// own, so binaries that don't know it refuse to start on the database.
func AddBreakingMigration(version int, name string, up, down MigrationFunc) {
	migrationRegistry[version] = Migration{Version: version, Name: name, Up: up, Down: down, Breaking: true}
}

// CompatVersion returns this binary's compat version: the highest compat of its migrations up to
// and including version maxVersion. A database whose compat version exceeds it is too new to run on.
func CompatVersion(maxVersion int) int {
	compat := 0
	for _, mig := range migrationRegistry {
		if mig.Version <= maxVersion {
			compat = max(compat, mig.Compat())
		}
	}
	return compat
}

// DelMigration deregisters a migration in the global registry
func DelMigration(version int) { delete(migrationRegistry, version) }

// SortedByVersionAsc returns all registered migrations, sorted by ascending version
func SortedByVersionAsc() []Migration {
	var migs []Migration
	for _, mig := range migrationRegistry {
		migs = append(migs, mig)
	}
	slices.SortFunc(migs, func(a, b Migration) int { return cmp.Compare(a.Version, b.Version) })
	return migs
}

// AsMap returns all migrations as a map
func AsMap() map[int]Migration {
	return maps.Clone(migrationRegistry)
}

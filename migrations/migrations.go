// Package migrations builds every .sql file of this directory into the program with go:embed and returns them as the
// list the bun migrator applies in file name order. It never opens a database connection itself.
package migrations

import (
	"embed"

	"github.com/uptrace/bun/migrate"
)

// files holds every SQL migration shipped inside the binary.
//
//go:embed *.sql
var files embed.FS

// New returns the list of migrations found in the embedded SQL files.
func New() (*migrate.Migrations, error) {
	m := migrate.NewMigrations()
	if err := m.Discover(files); err != nil {
		return nil, err
	}
	return m, nil
}

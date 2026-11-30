// Package synapse embeds the SQL migrations so the binary carries its own schema.
package synapse

import (
	"embed"
	"io/fs"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations returns the migrations/ folder: NNNN_name.sql files applied in
// file-name order.
func Migrations() fs.FS {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		panic(err) // the path is a constant; this cannot fail
	}
	return sub
}

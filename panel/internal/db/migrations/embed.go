// Package migrations embeds the goose SQL migrations of the panel.
package migrations

import "embed"

// FS contains all migration files.
//
//go:embed *.sql
var FS embed.FS

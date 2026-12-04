package dbassets

import "embed"

// MigrationsFS embeds all SQL goose migrations so the compiled mandala binary can run migrations in distroless prod.
//
//go:embed migrations/*.sql
var MigrationsFS embed.FS

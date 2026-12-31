// Package sql embeds query and migration contracts shared by the Go services.
package sql

import "embed"

//go:embed query/*/*.sql schema/*/migrations/*.sql
var Files embed.FS

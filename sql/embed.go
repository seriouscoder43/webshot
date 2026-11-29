// Package sql embeds query and migration contracts shared by the Go services.
package sql

import "embed"

//go:embed query/*.sql schema/*/migrations/*.sql
var Files embed.FS

// Query returns an embedded statement by its base name. A missing name means
// the Go caller and its SQL contract disagree, so Query panics.
func Query(name string) string {

	b, err := Files.ReadFile("query/" + name + ".sql")
	if err != nil {

		panic(err)
	}
	return string(b)
}

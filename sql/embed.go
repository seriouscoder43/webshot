// Package sql holds the unchanged SQL contracts shared with the service.
package sql

import "embed"

//go:embed query/*.sql schema/*/migrations/*.sql
var Files embed.FS

func Query(name string) string {

	b, err := Files.ReadFile("query/" + name + ".sql")
	if err != nil {

		panic(err)
	} // A missing embedded query is a build-time programming error.
	return string(b)
}

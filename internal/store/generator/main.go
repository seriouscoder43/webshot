// Command generator expands parameter comments in a temporary copy of the
// PostgreSQL queries before running sqlc from the repository root.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func main() {
	if len(os.Args) != 3 || (os.Args[2] != "generate" && os.Args[2] != "diff") {
		fmt.Fprintln(os.Stderr, "usage: generator SQLC generate|diff")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(sqlc, action string) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "webshot-sqlc-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	// Mirror sqlc.yaml's relative paths. Only the query inputs differ.
	if err := os.Mkdir(filepath.Join(work, "sql"), 0700); err != nil {
		return err
	}
	for _, path := range []string{"sqlc.yaml", "sql/schema", "internal"} {
		if err := os.Symlink(filepath.Join(root, path), filepath.Join(work, path)); err != nil {
			return err
		}
	}
	paths, err := filepath.Glob("sql/query/*/*.sql")
	if err != nil {
		return err
	}
	for _, path := range paths {
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		query, err := namedQuery(string(source))
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		target := filepath.Join(work, path)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(query), 0600); err != nil {
			return err
		}
	}

	cmd := exec.Command(sqlc, action)
	cmd.Dir = work
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

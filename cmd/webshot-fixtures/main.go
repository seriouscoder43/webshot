// webshot-fixtures generates development-only browser test assets.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/seriouscoder43/webshot/internal/fixtures"
)

func main() {
	state := flag.String("state", "build/dev/fixtures", "fixture output directory")
	assets := flag.String("assets", ".", "repository assets directory")
	flag.Parse()
	if _, err := fixtures.PrepareFixtures(*assets, *state); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

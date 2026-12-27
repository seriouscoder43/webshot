// benchmark-sampler streams container counters from the dev guest over SSH.
package main

import (
	"fmt"
	"os"

	"github.com/seriouscoder43/webshot/internal/benchmark/sampler"
)

func main() {
	if err := sampler.Stream(os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

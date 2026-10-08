package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/seriouscoder43/webshot/internal/isolation"
)

func main() {
	path := flag.String(
		"config",
		"/verification/settings.json",
		"verification configuration",
	)
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	if err := isolation.Run(ctx, *path); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

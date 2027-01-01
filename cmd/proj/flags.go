package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// Let main report parse errors once. Only explicit help prints the usage.
func parseFlags(flags *flag.FlagSet, args []string, usage string) error {
	flags.SetOutput(io.Discard)
	err := flags.Parse(args)
	if err == flag.ErrHelp {
		fmt.Fprintln(os.Stderr, usage)
		flags.SetOutput(os.Stderr)
		flags.PrintDefaults()
		return err
	}
	if err != nil {
		return fmt.Errorf("%s: %w", flags.Name(), err)
	}
	return nil
}

func parseOptions(flags *flag.FlagSet, args []string) error {
	if err := parseFlags(flags, args, "usage: go run ./cmd/proj "+flags.Name()); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%s: unexpected arguments: %v", flags.Name(), flags.Args())
	}
	return nil
}

func parseMode(flags *flag.FlagSet, args []string, modes ...string) (string, error) {
	mode := flags.String("mode", "dev", "deployment mode: "+strings.Join(modes, ", "))
	if err := parseOptions(flags, args); err != nil {
		return "", err
	}
	if !slices.Contains(modes, *mode) {
		return "", fmt.Errorf("invalid deployment mode %q for %s", *mode, flags.Name())
	}
	return *mode, nil
}

func parsePositionals(name, usage string, args []string) ([]string, error) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	if err := parseFlags(flags, args, usage); err != nil {
		return nil, err
	}
	return flags.Args(), nil
}

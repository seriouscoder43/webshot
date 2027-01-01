package main

import (
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
)

func staticBinaries(args []string) error {
	args, err := parsePositionals("static-binaries", "usage: go run ./cmd/proj static-binaries BINARY_DIR", args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return fmt.Errorf("static-binaries requires the binary directory")
	}
	entries, err := os.ReadDir(args[0])
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(args[0], entry.Name())
		if err := checkStatic(path); err != nil {
			return err
		}
	}
	return nil
}

// checkStatic checks that the shipped ELF can start without a dynamic loader
// or shared libraries.
func checkStatic(path string) error {
	file, err := elf.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	for _, program := range file.Progs {
		if program.Type == elf.PT_INTERP {
			return fmt.Errorf("dynamic interpreter in %s", path)
		}
	}
	needed, err := file.DynString(elf.DT_NEEDED)
	if err != nil {
		return err
	}
	if len(needed) != 0 {
		return fmt.Errorf("dynamic dependency in %s", path)
	}
	return nil
}

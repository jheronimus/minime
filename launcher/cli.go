package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"runtime"
)

// HandleCLI processes CLI flags such as -update before starting the GUI.
// Returns (true, exitCode) when a CLI command ran and the process should exit.
func HandleCLI(args []string) (bool, int) {
	fs := flag.NewFlagSet("minime", flag.ContinueOnError)
	doUpdate := fs.Bool("update", false, "check and install latest testing release")
	if err := fs.Parse(args); err != nil {
		return true, 2
	}

	if !*doUpdate {
		return false, 0
	}

	rootDir := "."
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/mnt/sdcard"); err == nil {
			rootDir = "/mnt/sdcard"
		}
	}

	ctx := context.Background()
	fmt.Println("[update] checking for testing release...")
	info, err := CheckUpdate(ctx, rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[update] error: %v\n", err)
		return true, 1
	}
	if !info.Available {
		fmt.Printf("[update] already up to date (board=%s commit=%s)\n", info.Board, info.LocalCommit)
		return true, 0
	}

	fmt.Printf("[update] new testing build available for %s (%d bytes)\n", info.Board, info.AssetSize)
	err = ApplyUpdate(ctx, rootDir, info, func(msg string) {
		fmt.Printf("[update] %s\n", msg)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[update] failed: %v\n", err)
		return true, 1
	}
	return true, 0
}

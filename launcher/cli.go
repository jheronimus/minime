package main

import (
	"context"
	"flag"
	"fmt"
	"os"
)

// cliOptions is the parsed command line the launcher starts with.
type cliOptions struct {
	// Shutdown shows the shutdown splash and powers the device off instead of
	// starting the launcher.
	Shutdown bool
}

// HandleCLI parses the command line and runs the one-shot commands (-update)
// before the GUI exists. handled is true when the process must exit with code
// instead of starting the launcher.
func HandleCLI(args []string) (opts cliOptions, handled bool, code int) {
	fs := flag.NewFlagSet("minime", flag.ContinueOnError)
	doUpdate := fs.Bool("update", false, "check and install latest testing release")
	shutdown := fs.Bool("shutdown", false, "display shutdown splash and power off")
	if err := fs.Parse(args); err != nil {
		return opts, true, 2
	}
	opts.Shutdown = *shutdown
	if !*doUpdate {
		return opts, false, 0
	}

	ctx := context.Background()
	rootDir := appRoot()

	fmt.Println("[update] checking for testing release...")
	update, err := CheckUpdates(ctx, rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[update] error: %v\n", err)
		return opts, true, 1
	}
	if !update.Available {
		fmt.Printf("[update] already up to date (board=%s commit=%s)\n", update.Board, update.MinimeCommit)
		return opts, true, 0
	}

	fmt.Printf("[update] new testing build available for %s (%d bytes)\n", update.Board, update.AssetSize)
	err = ApplyUpdate(ctx, rootDir, update, func(p UpdateProgress) {
		fmt.Printf("[update] %s\n", p.Message)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[update] failed: %v\n", err)
		return opts, true, 1
	}
	// Restart through the same path as the menu: shutdown splash first, then the
	// launcher releases the card so init can unmount it cleanly.
	if err := PowerOff(nil, true); err != nil {
		fmt.Fprintf(os.Stderr, "[update] restart failed: %v\n", err)
		return opts, true, 1
	}
	return opts, true, 0
}

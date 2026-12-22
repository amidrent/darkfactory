// Command df-items is a tombstone, not an upgrade for a running installation.
// Deprecated: retire installed copies through ops/cutover/items-retire.sh only.
// Even the old list/show path could bootstrap a writable SQLite database.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// Preserve the SSH error envelope and fail even for unknown commands. Never
// echo a legacy argument, open storage, dispatch SSH or translate into a write.
func run(args []string, stdout, stderr io.Writer) int {
	const code = 2
	const message = "df-items is retired; use dfc status and the Book owner inbox"
	if slices.Contains(args, "--json") || slices.Contains(args, "--json=true") {
		_ = json.NewEncoder(stdout).Encode(map[string]any{
			"error": map[string]any{"code": "df_items_retired", "message": message, "exit_code": code},
		})
	} else {
		fmt.Fprintln(stderr, message)
	}
	return code
}

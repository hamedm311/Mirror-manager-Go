// Command mirrord is the HostBaran mirror manager: agent, panel, fetcher and CLI in one binary.
package main

import (
	"fmt"
	"os"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: mirrord <agent|panel|fetcher|ctl|site|import-legacy|check-config|migrate|version> [flags]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("mirrord", version)
	case "agent":
		os.Exit(runAgent(os.Args[2:], os.Stderr))
	case "ctl":
		os.Exit(runCtl(os.Args[2:], ctlIO{in: os.Stdin, inIsTTY: stdinIsTTY(), out: os.Stdout, err: os.Stderr}))
	case "panel":
		os.Exit(runPanel(os.Args[2:], os.Stderr))
	case "fetcher":
		os.Exit(runFetcher(os.Args[2:], os.Stderr))
	case "site":
		os.Exit(runSite(os.Args[2:], os.Stdout, os.Stderr))
	case "check-config":
		os.Exit(runCheckConfig(os.Args[2:], os.Stdout, os.Stderr))
	case "import-legacy":
		os.Exit(runImportLegacy(os.Args[2:], os.Stdout, os.Stderr))
	case "migrate":
		os.Exit(runMigrate(os.Args[2:], os.Stdout, os.Stderr))
	default:
		fmt.Fprintf(os.Stderr, "mirrord: subcommand %q not implemented yet\n", os.Args[1])
		os.Exit(2)
	}
}

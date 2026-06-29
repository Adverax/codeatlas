// Command archcheck runs the architecture conformance import-guard (COMP-032,
// NFR-007) over the repository and exits non-zero if any bounded context directly
// imports another context's internal packages. It is the CI-runnable form of the
// same check exercised by TestArchitecture_NoCrossContextDirectImports.
//
// Usage:
//
//	archcheck [root]
//
// root defaults to the repository root discovered by walking up from the current
// directory to the nearest go.mod.
package main

import (
	"fmt"
	"os"

	"github.com/adverax/codeatlas/internal/observability/conformance"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "archcheck: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string) error {
	root := ""
	if len(args) > 0 {
		root = args[0]
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		root, err = conformance.FindRepoRoot(cwd)
		if err != nil {
			return err
		}
	}

	modulePath, err := conformance.FindModulePath(root)
	if err != nil {
		return err
	}

	violations, err := conformance.Check(root, modulePath)
	if err != nil {
		return err
	}
	if len(violations) > 0 {
		fmt.Fprintf(os.Stderr, "found %d cross-context import violation(s):\n", len(violations))
		for _, v := range violations {
			fmt.Fprintln(os.Stderr, "  "+v.String())
		}
		return fmt.Errorf("architecture conformance check failed")
	}
	fmt.Println("architecture conformance: OK (no cross-context import violations)")
	return nil
}

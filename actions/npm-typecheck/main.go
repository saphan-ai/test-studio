// Command npm-typecheck is the catalogue runner of the npm-typecheck action: it runs tsc
// --noEmit of the project's own config and writes npm-typecheck.junit.xml in the work directory,
// one case per checked file. Exit 0: every file type-checked. Exit 1: a file failed. Exit 2: the
// runner itself could not run.
package main

import (
	"os"

	"github.com/saphan-ai/test-studio/actions/internal/npmcheck"
)

func main() { os.Exit(npmcheck.Run(npmcheck.Typecheck, ".", os.Args[1:], os.Stderr)) }

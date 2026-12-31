// Command npm-check-dist is the catalogue runner of the npm-check-dist action: it rebuilds the
// project and compares the result with the committed dist/, writing npm-check-dist.junit.xml in
// the work directory, one case per dist file. Exit 0: rebuilt dist matches. Exit 1: a file
// differs or is missing. Exit 2: the runner itself could not run.
package main

import (
	"os"

	"github.com/saphan-ai/test-studio/actions/internal/npmcheck"
)

func main() { os.Exit(npmcheck.Run(npmcheck.Dist, ".", os.Args[1:], os.Stderr)) }

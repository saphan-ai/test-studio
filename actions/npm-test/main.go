// Command npm-test is the catalogue runner of the npm-test action: it runs the project's test
// script and writes npm-test.junit.xml in the work directory, one case naming the test script.
// Exit 0: the test script passed. Exit 1: it failed. Exit 2: the runner itself could not run.
package main

import (
	"os"

	"github.com/saphan-ai/test-studio/actions/internal/npmcheck"
)

func main() { os.Exit(npmcheck.Run(npmcheck.Test, ".", os.Args[1:], os.Stderr)) }

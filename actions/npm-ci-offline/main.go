// Command npm-ci-offline is the catalogue runner of the npm-ci-offline action: it installs from
// the lockfile with the network off and writes npm-ci-offline.junit.xml in the work directory.
// Exit 0: install clean. Exit 2: the install was refused (the cache lacks a package); the report
// names the package. The runner never reaches the network.
package main

import (
	"os"

	"github.com/saphan-ai/test-studio/actions/internal/npmcheck"
)

func main() { os.Exit(npmcheck.Run(npmcheck.Ci, ".", os.Args[1:], os.Stderr)) }

// Command smartproxy is the single-binary proxy pool service.
package main

import (
	"os"

	"github.com/fangwangme/SmartProxy/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}

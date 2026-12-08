// Command persofile checks SIM personalisation output files (vendor OUT
// files, CSV card data, key files) and hands their cards to provisioning
// tools. See package ota-platform/pkg/persofile/cli for the commands.
package main

import (
	"os"

	"ota-platform/pkg/persofile/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

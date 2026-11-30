package main

import (
	"os"

	"airgapbridge/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args))
}

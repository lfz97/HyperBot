package main

import (
	"fmt"
	"os"
)

func main() {
	if err := newRootCmd(defaultRunners()).Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "hyperbot:", err)
		os.Exit(1)
	}
}

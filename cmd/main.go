package main

import (
	"fmt"
	"os"

	"HyperBot/boot"
)

func printUsage() {
	fmt.Fprintln(os.Stderr, "Usage: HyperBot [serve]")
	fmt.Fprintln(os.Stderr, "  (no args)   Start interactive TUI mode")
	fmt.Fprintln(os.Stderr, "  serve       Start headless IM channel listener mode (aliases: -serve, --serve)")
	fmt.Fprintln(os.Stderr, "  -h, --help  Show this help message")
}

func main() {
	var err error
	switch len(os.Args) {
	case 1:
		err = boot.Boot()
	case 2:
		switch os.Args[1] {
		case "serve", "-serve", "--serve":
			err = boot.BootServe()
		case "help", "-h", "--help":
			printUsage()
			return
		default:
			fmt.Fprintf(os.Stderr, "hyperbot: unknown argument %q\n", os.Args[1])
			printUsage()
			os.Exit(2)
		}
	default:
		fmt.Fprintln(os.Stderr, "hyperbot: too many arguments")
		printUsage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hyperbot:", err)
		os.Exit(1)
	}
}

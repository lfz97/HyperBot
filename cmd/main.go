package main

import (
	"fmt"
	"os"
	"strings"

	"HyperBot/boot"
)

func printUsage() {
	fmt.Fprintln(os.Stderr, "Usage: HyperBot [init | serve [--addr <host:port>] [--token <token>]]")
	fmt.Fprintln(os.Stderr, "  (no args)                                 Attach interactive TUI client to running HyperBot serve daemon")
	fmt.Fprintln(os.Stderr, "  init                                      Interactive first-time setup wizard (model, optional IM channel, adapters.json)")
	fmt.Fprintln(os.Stderr, "  serve [--addr <addr>] [--token <token>]   Start resident HyperBot daemon (Gateway + HTTP/SSE + IM adapters)")
	fmt.Fprintln(os.Stderr, "  -h, --help                                Show this help message")
	fmt.Fprintln(os.Stderr, "Environment:")
	fmt.Fprintln(os.Stderr, "  HYPERBOT_HOME                             Override data/config root directory (default: ~/.hyperbot)")
	fmt.Fprintln(os.Stderr, "  HYPERBOT_LOG_LEVEL                        Override log level: debug, info, warn, error (default: debug)")
}

func parseServeArgs(args []string) (boot.ServeOptions, error) {
	var opts boot.ServeOptions
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--addr" || arg == "-addr":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("%s requires a value", arg)
			}
			opts.Addr = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--addr="):
			opts.Addr = strings.TrimSpace(strings.TrimPrefix(arg, "--addr="))
		case strings.HasPrefix(arg, "-addr="):
			opts.Addr = strings.TrimSpace(strings.TrimPrefix(arg, "-addr="))
		case arg == "--token" || arg == "-token":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("%s requires a value", arg)
			}
			opts.Token = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--token="):
			opts.Token = strings.TrimSpace(strings.TrimPrefix(arg, "--token="))
		case strings.HasPrefix(arg, "-token="):
			opts.Token = strings.TrimSpace(strings.TrimPrefix(arg, "-token="))
		case arg == "-h" || arg == "--help" || arg == "help":
			printUsage()
			os.Exit(0)
		default:
			return opts, fmt.Errorf("unknown serve argument %q", arg)
		}
	}
	return opts, nil
}

func main() {
	var err error
	args := os.Args[1:]
	switch {
	case len(args) == 0:
		err = boot.Boot()
	case args[0] == "init" || args[0] == "onboard":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help" || args[1] == "help") {
			printUsage()
			return
		}
		if len(args) > 1 {
			fmt.Fprintf(os.Stderr, "hyperbot: unknown init arguments %q\n", strings.Join(args[1:], " "))
			printUsage()
			os.Exit(2)
		}
		err = boot.BootInit()
	case args[0] == "serve" || args[0] == "-serve" || args[0] == "--serve":
		var opts boot.ServeOptions
		opts, err = parseServeArgs(args[1:])
		if err == nil {
			err = boot.BootServe(opts)
		}
	case len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help"):
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "hyperbot: unknown arguments %q\n", strings.Join(args, " "))
		printUsage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hyperbot:", err)
		os.Exit(1)
	}
}

// Command lunarproxy is a compact OpenAI-compatible daemon that wraps three
// pluggable backends:
//
//   - zkapi:      the zkapi-clientd daemon (private-ETH-paid inference)
//   - transport:  Tor (system daemon, reachability-checked) or ShadeNet
//     (local CONNECT proxy, spawned or reused)
//   - rewriter:   an optional local LLM endpoint called directly by lunarproxy
//
// lunarproxy supervises the daemons, offers a uniform deposit CLI for the
// zkAPI private balance and the ShadeNet membership stake, and proxies its
// own /v1 API to zkapi.
package main

import (
	"fmt"
	"os"
)

const version = "0.1.0"

// verbose gates debug-level detail. By default lunarproxy prints only
// high-level status (transport, funding, readiness); with --verbose the
// child daemons' full output is echoed live as well.
var verbose bool

// stripVerbose removes --verbose/-v from args and records the flag.
func stripVerbose(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		switch a {
		case "--verbose", "-v":
			verbose = true
		default:
			out = append(out, a)
		}
	}
	return out
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "lunarproxy: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	cmd, rest := args[0], args[1:]
	rest = stripVerbose(rest)
	switch cmd {
	case "config":
		return cmdConfig(rest)
	case "status":
		return cmdStatus(rest)
	case "deposit":
		return cmdDeposit(rest)
	case "start":
		return cmdStart(rest)
	case "help", "--help", "-h":
		usage()
		return nil
	case "version", "--version":
		fmt.Println("lunarproxy", version)
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func usage() {
	fmt.Print(`lunarproxy ` + version + ` — OpenAI-compatible wrapper around zkapi, Tor/ShadeNet and a local rewriter.

Usage:
  lunarproxy config [flags]        save settings; --testnet-password stores the zkapi
                                   sepolia testnet password once (no prompt on start)
  lunarproxy status                show component reachability and saved settings (redacted)
  lunarproxy deposit [zkapi|shadenet|all]
                                   fund the zkAPI private balance and/or the ShadeNet
                                   membership stake; prints an address, a minimum amount
                                   and the network (mainnet vs sepolia), then waits.
                                   Interruptible and resumable at every stage.
  lunarproxy start                 start (or reuse) the transport daemon and the zkapi
                                   daemon, wait for readiness and serve the OpenAI API.
                                   A missing/incomplete config starts the setup wizard.
                                   Ctrl-C stops everything cleanly.
  lunarproxy version

--verbose (any command) also echoes the child daemons' full output; by
default only high-level status is printed (transport, funding, readiness,
shutdown) plus the tail of a failing child in its error message.

Transport is pluggable and covers Tor and ShadeNet identically: config --transport
selects the route; zkapi is reconfigured on the next start.

Settings are saved in ` + defaultConfigPath() + ` (override with LUNARPROXY_CONFIG).
`)
}

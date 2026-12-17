// Command confine starts one plugin with the network block on it. The host runs it
// in place of the plugin; it applies the block (internal/confine) and becomes the
// plugin, so the plugin's code never runs without it and cannot lift it.
//
//	confine <dir> <path|url> <sum> [args...]    argv[0] is the plugin's name
//
// It is small on purpose: it starts in a few milliseconds and links no plugin code.
// An artifact named by URL is fetched here, before the block, and kept by digest in
// dir; a path is run as it is.
package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/internal/confine"
)

func main() {
	spec, err := confine.Parse(os.Args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	path, err := resolve(spec)
	if err != nil {
		fmt.Fprintln(os.Stderr, "confine:", err)
		os.Exit(126)
	}
	err = run(spec, path)
	fmt.Fprintln(os.Stderr, "confine:", err)
	os.Exit(126)
}

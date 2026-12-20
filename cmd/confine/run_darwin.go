package main

import (
	"os"
	"syscall"

	"hanzo.ai/cloud/internal/confine"
)

// run starts the plugin under a sandbox profile that refuses every network
// operation but unix sockets. The file is run by the path it was given, so a
// multi-call binary reached through a link sees its own name.
func run(s confine.Spec, path string) error {
	argv := append([]string{"sandbox-exec", "-p", confine.Profile, path}, s.Args...)
	return syscall.Exec("/usr/bin/sandbox-exec", argv, os.Environ())
}

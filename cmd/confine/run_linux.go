package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"hanzo.ai/cloud/internal/confine"
)

// run puts the block on this process and becomes the plugin. The plugin's file is
// opened first and run by descriptor, so the image that runs is the one just opened.
func run(s confine.Spec, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	exe := "/proc/self/fd/" + strconv.Itoa(int(f.Fd()))

	listener, err := confine.Apply()
	if err != nil {
		return err
	}
	if listener >= 0 {
		if err := handOver(listener, s.Name); err != nil {
			// The block holds; the host will not hear of refusals.
			fmt.Fprintln(os.Stderr, "confine: refusals will not be reported:", err)
		}
		unix.Close(listener)
	}
	if err := confine.Tidy(); err != nil {
		return err
	}
	err = syscall.Exec(exe, append([]string{s.Name}, s.Args...), os.Environ())
	runtime.KeepAlive(f)
	return err
}

// handOver gives the host the notification descriptor, over its confine socket.
func handOver(fd int, name string) error {
	dir := os.Getenv("ZIP_RUNTIME_DIR")
	if dir == "" {
		return fmt.Errorf("no runtime directory")
	}
	c, err := net.DialTimeout("unix", filepath.Join(dir, confine.SocketName), 2*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_, _, err = c.(*net.UnixConn).WriteMsgUnix([]byte(name), unix.UnixRights(fd), nil)
	return err
}

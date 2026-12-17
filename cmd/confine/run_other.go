//go:build !linux && !darwin

package main

import "errors"

import "hanzo.ai/cloud/internal/confine"

func run(confine.Spec, string) error {
	return errors.New("no network block on this platform; the host does not start plugins through it")
}

//go:build !darwin

package krun

import "errors"

var errNotMac = errors.New("krun isolations run on macOS only")

// LibDir is where libkrun is: nowhere, off macOS.
func LibDir() (string, error) { return "", errNotMac }

// Run runs a VM: never, off macOS.
func Run(string) error { return errNotMac }

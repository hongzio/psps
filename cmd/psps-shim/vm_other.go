//go:build !linux

package main

import "errors"

func vmInit([]string) error  { return errors.New("vm-init runs in a Linux VM only") }
func vmBuild([]string) error { return errors.New("vm-build runs in a Linux VM only") }

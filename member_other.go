//go:build !linux

package main

import "os"

func anonymousMember(*os.Root, string) (*os.File, func() error, func()) { return nil, nil, nil }

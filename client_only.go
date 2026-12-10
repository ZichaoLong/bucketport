//go:build !linux

package main

const linuxService = false

func serve(bool, string) error       { return clientOnly() }
func registry([]string) (any, error) { return nil, clientOnly() }

//go:build !linux

package main

func runDatasetMount([]string, options) error { return clientOnly() }

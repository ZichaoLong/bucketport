//go:build !linux

package main

func checkpointPoolLease(bool) (func(), error)         { return nil, clientOnly() }
func checkPool(string) error                           { return clientOnly() }
func checkAccountDir(string, int) error                { return clientOnly() }
func managedCheckpointWorker(string) error             { return clientOnly() }
func purgeManagedPool(string, bool) ([]string, error)  { return nil, clientOnly() }
func checkIsMount(string) error                        { return clientOnly() }
func managedTasks(string, string) (pendingList, error) { return nil, clientOnly() }

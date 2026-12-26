//go:build !freebsd

package cli

func (managedTree) checkMounts() error { return nil }

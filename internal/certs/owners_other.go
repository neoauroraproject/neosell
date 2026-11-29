//go:build !linux

package certs

import "errors"

func findOwners(int) ([]Proc, error) {
	return nil, errors.New("finding the port owner is supported on Linux only")
}

func runSystemctl(...string) error { return errors.New("systemctl is available on Linux only") }

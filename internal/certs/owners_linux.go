//go:build linux

package certs

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// findOwners lists the processes that hold a listening socket on port,
// using /proc only (no ss/lsof/fuser needed).
func findOwners(port int) ([]Proc, error) {
	inodes := map[uint64]bool{}
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		for _, ino := range parseListenInodes(fh, port) {
			inodes[ino] = true
		}
		fh.Close()
	}
	if len(inodes) == 0 {
		return nil, nil
	}
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []Proc
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		fds, err := os.ReadDir(filepath.Join("/proc", d.Name(), "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join("/proc", d.Name(), "fd", fd.Name()))
			if err != nil || !strings.HasPrefix(link, "socket:[") {
				continue
			}
			ino, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]"), 10, 64)
			if err != nil || !inodes[ino] {
				continue
			}
			comm, _ := os.ReadFile(filepath.Join("/proc", d.Name(), "comm"))
			cg, _ := os.ReadFile(filepath.Join("/proc", d.Name(), "cgroup"))
			out = append(out, Proc{PID: pid, Comm: strings.TrimSpace(string(comm)), Unit: unitFromCgroup(string(cg))})
			break
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no process found for the listening socket (another network namespace?)")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

func runSystemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

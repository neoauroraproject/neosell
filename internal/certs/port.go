package certs

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Proc is a process that listens on a port, with the systemd unit it belongs to.
type Proc struct {
	PID  int
	Comm string // process name from /proc/<pid>/comm
	Unit string // e.g. "nginx.service"; empty when the process is not a systemd service
}

func (p Proc) String() string {
	if p.Unit != "" {
		return fmt.Sprintf("%s (%s, pid %d)", p.Unit, p.Comm, p.PID)
	}
	return fmt.Sprintf("%s (pid %d)", p.Comm, p.PID)
}

// parseListenInodes reads /proc/net/tcp or /proc/net/tcp6 and returns the
// socket inodes listening on port.
func parseListenInodes(r io.Reader, port int) []uint64 {
	want := fmt.Sprintf(":%04X", port)
	var out []uint64
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	first := true
	for sc.Scan() {
		if first { // header
			first = false
			continue
		}
		f := strings.Fields(sc.Text())
		// sl local rem st tx:rx tr:when retrnsmt uid timeout inode
		if len(f) < 10 || f[3] != "0A" || !strings.HasSuffix(f[1], want) {
			continue
		}
		if ino, err := strconv.ParseUint(f[9], 10, 64); err == nil && ino != 0 {
			out = append(out, ino)
		}
	}
	return out
}

// unitFromCgroup finds the systemd service in /proc/<pid>/cgroup content
// (cgroup v2 "0::/system.slice/nginx.service" or the v1 name=systemd line).
func unitFromCgroup(data string) string {
	var path string
	for _, line := range strings.Split(data, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			path = parts[2]
			break
		}
		if parts[1] == "name=systemd" {
			path = parts[2]
		}
	}
	unit := ""
	for _, el := range strings.Split(path, "/") {
		if strings.HasSuffix(el, ".service") {
			unit = el // the deepest service wins (nested delegated cgroups)
		}
	}
	return unit
}

// Systemctl runs a systemctl command.
type Systemctl func(args ...string) error

// Pauser frees a TCP port for a short job: if something already listens on
// it, the owning systemd service is stopped and started again afterwards.
type Pauser struct {
	Owners    func(port int) ([]Proc, error) // default: read /proc (Linux)
	Systemctl Systemctl                      // default: run systemctl
	Listen    func(port int) (net.Listener, error)
	SelfPID   int
	Log       func(format string, args ...any)
	Wait      time.Duration // how long to wait for the port after stopping (default 20s)
}

// protected services are never stopped, whatever they listen on.
var protected = map[string]string{
	"neosell.service":       "it is Neo Sell itself",
	"neosell-agent.service": "it is the Neo Sell agent",
	"docker.service":        "the port is published by a Docker container — stop that container and retry",
	"containerd.service":    "the port is published by a container — stop that container and retry",
	"ssh.service":           "it is SSH",
	"sshd.service":          "it is SSH",
}

// units decides which services to stop, or explains why the port cannot be freed automatically.
func (p *Pauser) units(procs []Proc) ([]string, error) {
	seen := map[string]bool{}
	var units []string
	for _, pr := range procs {
		switch {
		case pr.PID == p.SelfPID:
			return nil, errors.New("the port is used by this Neo Sell process")
		case pr.PID == 1:
			return nil, errors.New("the port is held by systemd socket activation; disable that .socket unit and retry")
		case pr.Comm == "docker-proxy":
			return nil, errors.New("the port is published by a Docker container — stop that container and retry")
		case pr.Unit == "":
			return nil, fmt.Errorf("%s is not a systemd service; stop it yourself and retry", pr)
		case strings.HasPrefix(pr.Unit, "systemd-"):
			return nil, fmt.Errorf("%s is a system component; free the port yourself and retry", pr)
		}
		if why, ok := protected[pr.Unit]; ok {
			return nil, fmt.Errorf("will not stop %s: %s", pr.Unit, why)
		}
		if !seen[pr.Unit] {
			seen[pr.Unit] = true
			units = append(units, pr.Unit)
		}
	}
	return units, nil
}

func (p *Pauser) logf(format string, args ...any) {
	if p.Log != nil {
		p.Log(format, args...)
	}
}

func defaultListen(port int) (net.Listener, error) { return net.Listen("tcp", ":"+strconv.Itoa(port)) }

// Paused names the services With stopped and started again (for messages).
type Paused struct {
	Units      []string
	RestartErr error
}

// With runs fn with a listener on port. When the port is busy, the systemd
// service that owns it is stopped first and is always started again when fn
// returns — also when fn fails or panics.
func (p *Pauser) With(port int, fn func(net.Listener) error) (paused Paused, err error) {
	listen := p.Listen
	if listen == nil {
		listen = defaultListen
	}
	ln, lerr := listen(port)
	if lerr == nil {
		defer ln.Close()
		return paused, fn(ln)
	}
	owners := p.Owners
	if owners == nil {
		owners = findOwners
	}
	procs, oerr := owners(port)
	if oerr != nil {
		return paused, fmt.Errorf("port %d is busy (%v) and its owner could not be identified: %v", port, lerr, oerr)
	}
	if len(procs) == 0 {
		return paused, fmt.Errorf("port %d is busy: %v", port, lerr)
	}
	units, uerr := p.units(procs)
	if uerr != nil {
		return paused, fmt.Errorf("port %d: %w", port, uerr)
	}
	sc := p.Systemctl
	if sc == nil {
		sc = runSystemctl
	}

	// Restart in reverse order, whatever happens below.
	defer func() {
		for i := len(paused.Units) - 1; i >= 0; i-- {
			u := paused.Units[i]
			if e := sc("start", u); e != nil {
				paused.RestartErr = errors.Join(paused.RestartErr, e)
				p.logf("could not start %s again: %v — start it manually: systemctl start %s", u, e, u)
			} else {
				p.logf("%s started again", u)
			}
		}
	}()
	for _, u := range units {
		p.logf("port %d is used by %s; pausing it for the certificate", port, u)
		if e := sc("stop", u); e != nil {
			return paused, fmt.Errorf("stop %s: %w", u, e)
		}
		paused.Units = append(paused.Units, u)
	}
	wait := p.Wait
	if wait <= 0 {
		wait = 20 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		ln, lerr = listen(port)
		if lerr == nil {
			break
		}
		if time.Now().After(deadline) {
			return paused, fmt.Errorf("port %d is still busy after stopping %s: %v", port, strings.Join(units, ", "), lerr)
		}
		time.Sleep(250 * time.Millisecond)
	}
	defer ln.Close()
	return paused, fn(ln)
}

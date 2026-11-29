package certs

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

const procTCP = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 41234 1 0000000000000000 100 0 0 10 0
   1: 0100007F:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 41235 1 0000000000000000 100 0 0 10 0
   2: 00000000:01BB 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 50000 1 0000000000000000 100 0 0 10 0
   3: 0A00000F:0050 0B00000F:D431 01 00000000:00000000 00:00000000 00000000     0        0 60000 1 0000000000000000 100 0 0 10 0
`

func TestParseListenInodes(t *testing.T) {
	got := parseListenInodes(strings.NewReader(procTCP), 80)
	if len(got) != 2 || got[0] != 41234 || got[1] != 41235 {
		t.Fatalf("got %v, want [41234 41235] (listening only, not established)", got)
	}
	if got := parseListenInodes(strings.NewReader(procTCP), 443); len(got) != 1 || got[0] != 50000 {
		t.Fatalf("443: %v", got)
	}
}

func TestUnitFromCgroup(t *testing.T) {
	cases := map[string]string{
		"0::/system.slice/nginx.service\n": "nginx.service",
		"12:pids:/system.slice/apache2.service\n1:name=systemd:/system.slice/apache2.service\n": "apache2.service",
		"0::/system.slice/docker-3f2a.scope\n":                                                  "",
		"0::/user.slice/user-0.slice/session-4.scope\n":                                         "",
		"0::/system.slice/x-ui.service/sub\n":                                                   "x-ui.service",
	}
	for in, want := range cases {
		if got := unitFromCgroup(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

// fakePort simulates port 80: busy while the owning unit is running.
type fakePort struct {
	busy  bool
	calls []string
}

type fakeLn struct{ net.Listener }

func (f *fakePort) listen(int) (net.Listener, error) {
	if f.busy {
		return nil, errors.New("address already in use")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	return fakeLn{l}, err
}

func (f *fakePort) systemctl(args ...string) error {
	f.calls = append(f.calls, strings.Join(args, " "))
	switch args[0] {
	case "stop":
		f.busy = false
	case "start":
		f.busy = true
	}
	return nil
}

func TestWithPausesAndRestarts(t *testing.T) {
	fp := &fakePort{busy: true}
	p := &Pauser{Listen: fp.listen, Systemctl: fp.systemctl, SelfPID: 999, Wait: time.Second,
		Owners: func(int) ([]Proc, error) {
			return []Proc{{PID: 10, Comm: "nginx", Unit: "nginx.service"}, {PID: 11, Comm: "nginx", Unit: "nginx.service"}}, nil
		}}
	ran := false
	res, err := p.With(80, func(net.Listener) error {
		ran = true
		if fp.busy {
			t.Fatal("fn ran while the port was busy")
		}
		return errors.New("validation failed")
	})
	if !ran || err == nil || err.Error() != "validation failed" {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if strings.Join(fp.calls, ",") != "stop nginx.service,start nginx.service" {
		t.Fatalf("calls %v", fp.calls)
	}
	if len(res.Units) != 1 || !fp.busy {
		t.Fatalf("service not restarted: %+v busy=%v", res, fp.busy)
	}
}

func TestWithFreePortTouchesNothing(t *testing.T) {
	fp := &fakePort{}
	p := &Pauser{Listen: fp.listen, Systemctl: fp.systemctl,
		Owners: func(int) ([]Proc, error) { t.Fatal("owners looked up"); return nil, nil }}
	if _, err := p.With(80, func(net.Listener) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(fp.calls) != 0 {
		t.Fatalf("calls %v", fp.calls)
	}
}

func TestWithRefuses(t *testing.T) {
	cases := []Proc{
		{PID: 5, Comm: "docker-proxy", Unit: "docker.service"},
		{PID: 6, Comm: "python3", Unit: ""},
		{PID: 7, Comm: "neosell", Unit: "neosell.service"},
		{PID: 1, Comm: "systemd", Unit: ""},
		{PID: 999, Comm: "neosell", Unit: "neosell.service"},
	}
	for _, pr := range cases {
		fp := &fakePort{busy: true}
		p := &Pauser{Listen: fp.listen, Systemctl: fp.systemctl, SelfPID: 999,
			Owners: func(int) ([]Proc, error) { return []Proc{pr}, nil }}
		_, err := p.With(80, func(net.Listener) error { t.Fatal("ran"); return nil })
		if err == nil || len(fp.calls) != 0 {
			t.Errorf("%v: err=%v calls=%v", pr, err, fp.calls)
		}
	}
}

func TestWithRestartsOnPanic(t *testing.T) {
	fp := &fakePort{busy: true}
	p := &Pauser{Listen: fp.listen, Systemctl: fp.systemctl, Wait: time.Second,
		Owners: func(int) ([]Proc, error) { return []Proc{{PID: 3, Comm: "apache2", Unit: "apache2.service"}}, nil }}
	func() {
		defer func() { recover() }()
		p.With(80, func(net.Listener) error { panic("boom") })
	}()
	if !fp.busy || fp.calls[len(fp.calls)-1] != "start apache2.service" {
		t.Fatalf("not restarted after panic: %v", fp.calls)
	}
}

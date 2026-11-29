// Package certs issues and renews the panel's Let's Encrypt certificate.
//
// HTTP-01 needs port 80 only for the few seconds of validation. If another
// service (nginx, apache, …) listens there, it is paused for that moment and
// started again right after — on first issuance and on every renewal. The
// panel reloads the new certificate without a restart.
package certs

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
)

// RenewBefore is how long before expiry the certificate is renewed.
const RenewBefore = 30 * 24 * time.Hour

// ErrBusy means another Neo Sell process is issuing the certificate right now.
var ErrBusy = errors.New("another certificate request is in progress")

type Manager struct {
	Domain       string
	Email        string
	Dir          string // holds cert.pem, key.pem, account.key
	DirectoryURL string // default: Let's Encrypt production
	Port         int    // HTTP-01 port (default 80)
	Pauser       *Pauser
	Fallback     *tls.Certificate // served until a real certificate exists
	Log          func(format string, args ...any)

	mu      sync.Mutex
	cur     *tls.Certificate
	mod     time.Time
	checked time.Time

	stMu    sync.Mutex
	lastErr string
	lastTry time.Time
	paused  []string
}

func (m *Manager) CertPath() string    { return filepath.Join(m.Dir, "cert.pem") }
func (m *Manager) KeyPath() string     { return filepath.Join(m.Dir, "key.pem") }
func (m *Manager) accountPath() string { return filepath.Join(m.Dir, "account.key") }

func (m *Manager) logf(format string, args ...any) {
	if m.Log != nil {
		m.Log(format, args...)
	}
}

// Load reads the stored certificate (nil when there is none yet).
func (m *Manager) Load() (*tls.Certificate, error) {
	c, err := tls.LoadX509KeyPair(m.CertPath(), m.KeyPath())
	if err != nil {
		return nil, err
	}
	if c.Leaf == nil {
		c.Leaf, _ = x509.ParseCertificate(c.Certificate[0])
	}
	return &c, nil
}

// GetCertificate is the tls.Config hook: the stored certificate, reloaded
// when its file changes (checked at most every 30 seconds), else the fallback.
func (m *Manager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cur == nil || time.Since(m.checked) > 30*time.Second {
		m.checked = time.Now()
		if st, err := os.Stat(m.CertPath()); err == nil && !st.ModTime().Equal(m.mod) {
			if c, err := m.Load(); err == nil {
				m.cur, m.mod = c, st.ModTime()
			}
		}
	}
	if m.cur != nil {
		return m.cur, nil
	}
	if m.Fallback != nil {
		return m.Fallback, nil
	}
	return nil, errors.New("no certificate yet")
}

// Valid reports whether the stored certificate covers the domain and does
// not need renewing yet, and its expiry.
func (m *Manager) Valid() (bool, time.Time) {
	c, err := m.Load()
	if err != nil || c.Leaf == nil {
		return false, time.Time{}
	}
	if c.Leaf.VerifyHostname(m.Domain) != nil {
		return false, c.Leaf.NotAfter
	}
	return time.Until(c.Leaf.NotAfter) > RenewBefore, c.Leaf.NotAfter
}

// Status for the admin panel.
type Status struct {
	Domain    string    `json:"domain"`
	Issued    bool      `json:"issued"`
	NotAfter  time.Time `json:"not_after,omitempty"`
	LastTry   time.Time `json:"last_try,omitempty"`
	LastError string    `json:"last_error,omitempty"`
	Paused    []string  `json:"paused,omitempty"` // services paused during the last issuance
}

func (m *Manager) Status() Status {
	s := Status{Domain: m.Domain}
	if c, err := m.Load(); err == nil && c.Leaf != nil && c.Leaf.VerifyHostname(m.Domain) == nil {
		s.Issued, s.NotAfter = true, c.Leaf.NotAfter
	}
	m.stMu.Lock()
	s.LastTry, s.LastError, s.Paused = m.lastTry, m.lastErr, m.paused
	m.stMu.Unlock()
	return s
}

// lock makes sure only one process (panel or CLI) talks to Let's Encrypt at a time.
func (m *Manager) lock() (func(), error) {
	p := filepath.Join(m.Dir, ".lock")
	for i := 0; i < 2; i++ {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprint(f, os.Getpid())
			f.Close()
			return func() { os.Remove(p) }, nil
		}
		st, serr := os.Stat(p)
		if serr == nil && time.Since(st.ModTime()) > 15*time.Minute {
			os.Remove(p) // left behind by a crashed run
			continue
		}
		return nil, ErrBusy
	}
	return nil, ErrBusy
}

func (m *Manager) accountKey() (crypto.Signer, error) {
	if b, err := os.ReadFile(m.accountPath()); err == nil {
		if blk, _ := pem.Decode(b); blk != nil {
			return x509.ParseECPrivateKey(blk.Bytes)
		}
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, _ := x509.MarshalECPrivateKey(k)
	if err := writeAtomic(m.accountPath(), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})); err != nil {
		return nil, err
	}
	return k, nil
}

// Obtain issues (or renews) the certificate now.
func (m *Manager) Obtain(ctx context.Context) (err error) {
	if m.Domain == "" {
		return errors.New("no domain set")
	}
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return err
	}
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	var paused []string
	defer func() {
		m.stMu.Lock()
		m.lastTry, m.paused = time.Now(), paused
		m.lastErr = ""
		if err != nil {
			m.lastErr = err.Error()
		}
		m.stMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	key, err := m.accountKey()
	if err != nil {
		return fmt.Errorf("account key: %w", err)
	}
	cl := &acme.Client{Key: key, DirectoryURL: m.DirectoryURL, UserAgent: "neosell"}
	var contact []string
	if m.Email != "" {
		contact = []string{"mailto:" + m.Email}
	}
	if _, err := cl.Register(ctx, &acme.Account{Contact: contact}, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return fmt.Errorf("let's encrypt account: %w", err)
	}
	order, err := cl.AuthorizeOrder(ctx, acme.DomainIDs(m.Domain))
	if err != nil {
		return fmt.Errorf("order: %w", err)
	}

	// Collect pending HTTP-01 challenges; reused valid authorizations need none.
	type pending struct {
		authzURL string
		chal     *acme.Challenge
	}
	var todo []pending
	tokens := map[string]string{}
	for _, u := range order.AuthzURLs {
		z, err := cl.GetAuthorization(ctx, u)
		if err != nil {
			return fmt.Errorf("authorization: %w", err)
		}
		if z.Status == acme.StatusValid {
			continue
		}
		var ch *acme.Challenge
		for _, c := range z.Challenges {
			if c.Type == "http-01" {
				ch = c
			}
		}
		if ch == nil {
			return errors.New("let's encrypt offered no http-01 challenge")
		}
		resp, err := cl.HTTP01ChallengeResponse(ch.Token)
		if err != nil {
			return err
		}
		tokens[cl.HTTP01ChallengePath(ch.Token)] = resp
		todo = append(todo, pending{u, ch})
	}

	if len(todo) > 0 {
		port := m.Port
		if port == 0 {
			port = 80
		}
		pz := m.Pauser
		if pz == nil {
			pz = &Pauser{SelfPID: os.Getpid(), Log: m.Log}
		}
		var verr error
		res, perr := pz.With(port, func(ln net.Listener) error {
			srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if v, ok := tokens[r.URL.Path]; ok {
					w.Header().Set("Content-Type", "text/plain")
					w.Write([]byte(v))
					return
				}
				http.NotFound(w, r)
			})}
			go srv.Serve(ln)
			defer srv.Close()
			m.logf("validating %s with Let's Encrypt …", m.Domain)
			for _, t := range todo {
				if _, err := cl.Accept(ctx, t.chal); err != nil {
					verr = fmt.Errorf("accept challenge: %w", err)
					return verr
				}
				if _, err := cl.WaitAuthorization(ctx, t.authzURL); err != nil {
					verr = fmt.Errorf("validation failed: %w", explain(err))
					return verr
				}
			}
			return nil
		})
		paused = res.Units
		if perr != nil {
			return perr
		}
	}

	orderURL := order.URI
	order, err = cl.WaitOrder(ctx, orderURL)
	if err != nil {
		return fmt.Errorf("order: %w", err)
	}
	ck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: m.Domain}, DNSNames: []string{m.Domain}}, ck)
	if err != nil {
		return err
	}
	ders, _, err := cl.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		// Some CAs omit the Location header on finalize, which the client needs
		// to keep polling; poll the order URL we already know instead.
		if o, werr := cl.WaitOrder(ctx, orderURL); werr == nil && o.Status == acme.StatusValid && o.CertURL != "" {
			ders, err = cl.FetchCert(ctx, o.CertURL, true)
		}
		if err != nil {
			return fmt.Errorf("issue certificate: %w", err)
		}
	}
	var chain []byte
	for _, d := range ders {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d})...)
	}
	kb, _ := x509.MarshalECPrivateKey(ck)
	if err := writeAtomic(m.KeyPath(), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})); err != nil {
		return err
	}
	if err := writeAtomic(m.CertPath(), chain); err != nil {
		return err
	}
	m.mu.Lock()
	m.checked = time.Time{} // reload on the next handshake
	m.mu.Unlock()
	return nil
}

// explain turns the common validation failures into advice.
func explain(err error) error {
	var ae *acme.AuthorizationError
	if errors.As(err, &ae) {
		var parts []string
		for _, e := range ae.Errors {
			parts = append(parts, e.Error())
		}
		msg := strings.Join(parts, "; ")
		if msg == "" {
			msg = err.Error()
		}
		hint := ""
		switch {
		case strings.Contains(msg, "dns") || strings.Contains(msg, "NXDOMAIN"):
			hint = " — check the domain's A record"
		case strings.Contains(msg, "connection") || strings.Contains(msg, "timeout") || strings.Contains(msg, "Timeout"):
			hint = " — port 80 must be reachable from the internet (firewall, CDN proxy off)"
		}
		return errors.New(msg + hint)
	}
	return err
}

// Loop keeps the certificate issued and renewed until ctx ends.
func (m *Manager) Loop(ctx context.Context) {
	backoff := 15 * time.Minute
	for {
		wait := 12 * time.Hour
		if ok, _ := m.Valid(); !ok {
			err := m.Obtain(ctx)
			switch {
			case ctx.Err() != nil:
				return // shutting down
			case err == nil:
				_, exp := m.Valid()
				m.logf("certificate for %s issued, valid until %s", m.Domain, exp.Format("2006-01-02"))
				backoff = 15 * time.Minute
			case errors.Is(err, ErrBusy):
				wait = time.Minute
			default:
				m.logf("certificate for %s failed: %v (retry in %s)", m.Domain, err, backoff)
				wait = backoff
				if backoff < 12*time.Hour {
					backoff *= 2
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

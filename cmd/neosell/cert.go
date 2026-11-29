package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"neosell/internal/app"
	"neosell/internal/certs"
	"neosell/internal/config"
)

// neosell cert issue|status [-force]
func certCmd(args []string) error {
	sub := "status"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("cert", flag.ExitOnError)
	cfgPath := cfgFlag(fs)
	force := fs.Bool("force", false, "renew even when the certificate is still valid")
	fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	switch sub {
	case "status":
		if cfg.Domain == "" || cfg.TLS != "acme" {
			fmt.Println("  Let's Encrypt is off (no domain). Set one with: neosell → Set domain & SSL")
			return nil
		}
		st := app.CertManager(cfg).Status()
		if !st.Issued {
			warnf("no certificate for %s yet — run: neosell cert issue", cfg.Domain)
			return nil
		}
		okf("%s — valid until %s (%d days)", cfg.Domain, st.NotAfter.Format("2006-01-02"), int(time.Until(st.NotAfter).Hours()/24))
		return nil
	case "issue", "renew":
		if err := requireRootLinux(); err != nil {
			return err
		}
		if cfg.Domain == "" || cfg.TLS != "acme" {
			return errors.New("no domain set — use: neosell → Set domain & SSL")
		}
		return issueCert(cfg, *force)
	}
	return fmt.Errorf("usage: neosell cert issue|status [-force]")
}

// issueCert gets the certificate now, printing which service (if any) is
// paused to free port 80 and confirming it is running again.
func issueCert(cfg config.Config, force bool) error {
	m := app.CertManager(cfg)
	if ok, exp := m.Valid(); ok && !force {
		okf("certificate for %s is valid until %s", cfg.Domain, exp.Format("2006-01-02"))
		return nil
	}
	m.Log = func(format string, a ...any) { fmt.Printf("  "+cDim+"· "+format+cReset+"\n", a...) }
	fmt.Printf("  requesting a Let's Encrypt certificate for %s …\n", cfg.Domain)
	ctx := context.Background()
	var err error
	for i := 0; i < 60; i++ {
		if err = m.Obtain(ctx); !errors.Is(err, certs.ErrBusy) {
			break
		}
		if i == 0 {
			fmt.Println("  " + cDim + "the panel is requesting it right now; waiting …" + cReset)
		}
		time.Sleep(3 * time.Second)
	}
	if err != nil {
		return fmt.Errorf("certificate: %w", err)
	}
	_, exp := m.Valid()
	okf("certificate issued for %s (valid until %s)", cfg.Domain, exp.Format("2006-01-02"))
	fmt.Println("  " + cDim + "Renewal is automatic; services on port 80 are paused only for those seconds." + cReset)
	return nil
}

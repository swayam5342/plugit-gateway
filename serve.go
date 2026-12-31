package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

// serve runs the gateway until ctx is done, reloading the config when it or a
// file it names changes. ready, if set, gets the address once listening.
func serve(ctx context.Context, path string, every time.Duration, log *slog.Logger, ready func(net.Addr)) error {
	files := []string{path}
	stamp := fileStamp(files)
	cfg, err := readConfig(path)
	if err != nil {
		return err
	}
	files, stamp = watch(cfg, stamp)
	srvCtx, stopServers := context.WithCancel(context.WithoutCancel(ctx))
	defer stopServers()
	g := newGateway(srvCtx, log)
	var cert atomic.Pointer[tls.Certificate]
	apply := func(cfg *Config) error {
		var c *tls.Certificate
		if cfg.TLS != nil {
			pair, err := tls.LoadX509KeyPair(cfg.abs(cfg.TLS.Cert), cfg.abs(cfg.TLS.Key))
			if err != nil {
				return fmt.Errorf("tls: %w", err)
			}
			c = &pair
		}
		if err := g.Apply(cfg); err != nil {
			return err
		}
		if c != nil {
			cert.Store(c)
		}
		return nil
	}
	if err := apply(cfg); err != nil {
		return err
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv := httpServer(g, log)
	failed := make(chan error, 2)
	go func() {
		if cfg.TLS == nil {
			failed <- srv.Serve(ln)
			return
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert.Load(), nil }}
		failed <- srv.ServeTLS(ln, "", "")
	}()
	defer func() { _ = srv.Close() }()

	if cfg.AdminListen != "" {
		aln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.AdminListen)
		if err != nil {
			return fmt.Errorf("admin_listen: %w", err)
		}
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", g.metrics)
		admin := httpServer(mux, log)
		go func() { failed <- admin.Serve(aln) }()
		defer func() { _ = admin.Close() }()
	}
	log.Info("serving", "addr", ln.Addr().String(), "tls", cfg.TLS != nil, "tenants", len(cfg.Tenants), "keys", len(cfg.Keys))
	if ready != nil {
		ready(ln.Addr())
	}

	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Info("stopping")
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			// Open streams never go idle, so running out of time is normal.
			// Docker kills a container 10 s after asking it to stop.
			if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return nil
		case err := <-failed:
			return err
		case <-tick.C:
			if fileStamp(files) == stamp {
				continue
			}
			files = []string{path}
			stamp = fileStamp(files)
			next, err := readConfig(path)
			if err == nil {
				files, stamp = watch(next, stamp)
				err = apply(next)
			}
			g.metrics.reload(err == nil)
			if err != nil {
				log.Error("reload failed; still serving the previous config", "err", err)
				continue
			}
			if next.Listen != cfg.Listen || next.AdminListen != cfg.AdminListen || (next.TLS == nil) != (cfg.TLS == nil) {
				log.Warn("listen, admin_listen and turning tls on or off need a restart")
			}
			log.Info("reloaded", "tenants", len(next.Tenants), "keys", len(next.Keys))
		}
	}
}

func httpServer(h http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
}

// watch is the files cfg depends on and their stamp. cfgStamp is the config
// file's own, taken before it was read: a change made while loading is then
// seen as one next time.
func watch(cfg *Config, cfgStamp string) (files []string, stamp string) {
	files = cfg.files()
	return files, cfgStamp + fileStamp(files[1:])
}

// fileStamp changes when any of the files does. A missing file has its own
// stamp, so its return is a change too.
func fileStamp(paths []string) string {
	var s []byte
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil { // #nosec G703 -- paths from the operator's config
			s = fmt.Appendf(s, "%q %d %d\n", p, fi.Size(), fi.ModTime().UnixNano())
		} else {
			s = fmt.Appendf(s, "%q missing\n", p)
		}
	}
	return string(s)
}

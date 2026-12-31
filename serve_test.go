package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	core "github.com/swayam5342/plugit-core"
)

// writeCert writes a self-signed localhost certificate to f's folder and
// returns a pool that trusts it.
func (f *fixture) writeCert(t *testing.T, serial int64) *x509.CertPool {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "cert.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	f.write(t, "key.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})))
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestServeTLSAndReloadOnChange(t *testing.T) {
	f := newFixture(t)
	pool := f.writeCert(t, 1)
	f.cfg.Listen, f.cfg.TLS = "0.0.0.0:0", &TLSFiles{Cert: "cert.pem", Key: "key.pem"}
	free, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.AdminListen = free.Addr().String()
	_ = free.Close()
	f.save(t)

	ctx, stop := context.WithCancel(t.Context())
	log := &syncBuffer{}
	addr, done := make(chan net.Addr, 1), make(chan error, 1)
	go func() {
		done <- serve(ctx, f.path(), 20*time.Millisecond, slog.New(slog.NewJSONHandler(log, nil)), func(a net.Addr) { addr <- a })
	}()
	var url string
	select {
	case a := <-addr:
		_, port, _ := net.SplitHostPort(a.String())
		url = "https://127.0.0.1:" + port
	case err := <-done:
		t.Fatal(err)
	}
	transport := func(pool *x509.CertPool) *http.Transport {
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
		t.Cleanup(tr.CloseIdleConnections)
		return tr
	}
	s, err := connect(t, url+"/pets/mcp", f.bob, transport(pool))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t.Context(), s, "find_pet"); err != nil {
		t.Fatal(err)
	}

	// A broken file is reported, and the gateway goes on with what it had.
	good, err := os.ReadFile(f.path())
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "gateway.json", "{")
	waitFor(t, "the failed reload", func() bool { return strings.Contains(log.String(), "reload failed") })
	if _, err := call(t.Context(), s, "find_pet"); err != nil {
		t.Errorf("after a failed reload: %v", err)
	}
	f.write(t, "gateway.json", string(good))
	waitFor(t, "the reload", func() bool { return strings.Contains(log.String(), `"msg":"reloaded"`) })

	// A renewed certificate is served without a restart.
	renewed := f.writeCert(t, 2)
	waitFor(t, "the renewed certificate", func() bool {
		s, err := connect(t, url+"/pets/mcp", f.bob, transport(renewed))
		return err == nil && s != nil
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+f.cfg.AdminListen+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if b, _ := io.ReadAll(res.Body); !strings.Contains(string(b), `outcome="ok"} 2`) {
		t.Errorf("metrics:\n%s", b)
	}

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve didn't stop")
	}
}

func TestConfigErrors(t *testing.T) {
	edit := func(change func(*Tenant)) func(*fixture) {
		return func(f *fixture) {
			p := f.cfg.Tenants["pets"]
			change(&p)
			f.cfg.Tenants["pets"] = p
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*fixture)
		want   string
	}{
		{"open to the network without TLS", func(f *fixture) { f.cfg.Listen = ":8080" }, "plain text"},
		{"bad address", func(f *fixture) { f.cfg.Listen = "8080" }, "listen"},
		{"half of tls", func(f *fixture) { f.cfg.TLS = &TLSFiles{Cert: "c"} }, "cert and key"},
		{"no keys", func(f *fixture) { f.cfg.Keys = nil }, "nobody could connect"},
		{"no tenants", func(f *fixture) { f.cfg.Tenants = nil }, "tenants: none"},
		{"a raw key as the hash", func(f *fixture) { f.cfg.Keys[0].SHA256 = f.alice }, "64 hex digits"},
		{"one key twice", func(f *fixture) { f.cfg.Keys[1].SHA256 = strings.ToUpper(f.cfg.Keys[0].SHA256) }, "same key"},
		{"one name twice", func(f *fixture) { f.cfg.Keys[1].Name = "alice" }, "used twice"},
		{"key for no tenant", func(f *fixture) { f.cfg.Keys[0].Tenants = nil }, "opens nothing"},
		{"key for an unknown tenant", func(f *fixture) { f.cfg.Keys[0].Tenants = []string{"nope"} }, `"nope"`},
		{"bad tenant name", func(f *fixture) { f.cfg.Tenants["a/b"] = f.cfg.Tenants["pets"] }, "1-63"},
		{"no endpoint", edit(func(p *Tenant) { p.Endpoint = "" }), "endpoint"},
		{"bad mode", edit(func(p *Tenant) { p.Mode = "yolo" }), "mode"},
		{"bad rate", edit(func(p *Tenant) { p.RateLimit = "lots" }), "rate_limit"},
		{"bad timeout", edit(func(p *Tenant) { p.Timeout = "-1s" }), "timeout"},
		{"nothing selected", edit(func(p *Tenant) { p.Tools = nil }), "list tools"},
		{"secret from two places", edit(func(p *Tenant) { p.Credential.Env = "X" }), "one of env and file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.change(f)
			f.save(t)
			_, err := readConfig(f.path())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one about %q", err, tc.want)
			}
			if strings.Contains(err.Error(), f.alice) {
				t.Error("the error repeats a key")
			}
		})
	}

	f := newFixture(t)
	f.write(t, "gateway.json", `{"behind_proxi": true}`)
	if _, err := readConfig(f.path()); err == nil || !strings.Contains(err.Error(), "behind_proxi") {
		t.Errorf("misspelt setting: err = %v", err)
	}
	for _, change := range []func(*fixture){
		func(f *fixture) { f.cfg.Listen, f.cfg.BehindProxy = ":8080", true },
		func(f *fixture) { f.cfg.Listen = "[::1]:8080" },
	} {
		f := newFixture(t)
		change(f)
		f.save(t)
		if _, err := readConfig(f.path()); err != nil {
			t.Error(err)
		}
	}
}

func TestCredentialErrorsDontStartATenant(t *testing.T) {
	f := newFixture(t)
	f.write(t, "token", "\n")
	g := newGateway(t.Context(), slog.New(slog.DiscardHandler))
	if err := f.apply(t, g); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Errorf("empty secret file: err = %v", err)
	}
	f.write(t, "token", "x")
	t.Setenv("FILMS_TOKEN", "")
	if err := f.apply(t, g); err == nil || !strings.Contains(err.Error(), "FILMS_TOKEN is not set") {
		t.Errorf("unset variable: err = %v", err)
	}
}

func TestCommands(t *testing.T) {
	f := newFixture(t)
	pets := f.cfg.Tenants["pets"]
	pets.Mode = core.ModeConfirmWrites
	f.cfg.Tenants["pets"] = pets
	f.save(t)
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"check", "-config", f.path()}, []string{"films", "query film", "find_pet", "GET /pets/{id}", "allow", "addPet", "confirm"}},
		{[]string{"tools", "testdata/pets.json"}, []string{"GET /pets/{id}", "read-only", "POST /pets", "write", "listPets"}},
	} {
		var out, errOut bytes.Buffer
		if err := run(t.Context(), tc.args, &out, &errOut); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		for _, w := range tc.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%v printed no %q:\n%s", tc.args, w, out.String())
			}
		}
	}
	for _, args := range [][]string{nil, {"nope"}, {"key"}, {"tools"}, {"serve", "extra"}} {
		if err := run(t.Context(), args, io.Discard, io.Discard); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

// The example configs must stay valid.
func TestExampleConfigs(t *testing.T) {
	for _, p := range []string{"example/gateway.json", "example/config/gateway.json"} {
		if _, err := readConfig(p); err != nil {
			t.Error(err)
		}
	}
}

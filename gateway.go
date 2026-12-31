package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	core "github.com/swayam5342/plugit-core"
	"github.com/swayam5342/plugit-core/model"
)

// toolset names the one selection each tenant has, for core's GraphQL
// response fields.
const toolset = "default"

// drainTime is how long a replaced server keeps finishing its calls.
const drainTime = 30 * time.Second

type keyHash = [sha256.Size]byte

// grant is one key's access to one tenant.
type grant struct {
	key    keyHash
	tenant string
}

// tenant is a loaded API. It is immutable, and shared by its grants' servers.
type tenant struct {
	sum      [sha256.Size]byte // of everything it was built from
	server   core.ServerConfig // without Recorder
	warnings []string
}

// client is the MCP server of one grant. A server for each keeps sessions,
// rate limits and confirmations apart between keys, puts the key's name on
// each call record, and lets a revoked key's open streams be cut.
type client struct {
	srv     *core.Server
	handler http.Handler
	key     string
	from    *tenant
}

// state is what requests are served from. It is replaced whole.
type state struct {
	keys    map[keyHash]string // to the key's name
	tenants map[string]*tenant
	clients map[grant]*client
}

// Gateway serves each tenant at /{tenant}/mcp to the keys that may use it.
type Gateway struct {
	ctx     context.Context // bounds every server
	log     *slog.Logger
	metrics *metrics
	drain   time.Duration
	applyMu sync.Mutex
	state   atomic.Pointer[state]
}

func newGateway(ctx context.Context, log *slog.Logger) *Gateway {
	g := &Gateway{ctx: ctx, log: log, metrics: newMetrics(), drain: drainTime}
	g.state.Store(&state{})
	return g
}

// Apply switches to cfg. On an error nothing changes: the gateway keeps
// serving what it had. Servers whose tenant and key didn't change keep their
// sessions.
func (g *Gateway) Apply(cfg *Config) (err error) {
	g.applyMu.Lock()
	defer g.applyMu.Unlock()
	old := g.state.Load()
	next := &state{keys: map[keyHash]string{}, tenants: map[string]*tenant{}, clients: map[grant]*client{}}
	var built []*core.Server
	defer func() {
		if err != nil {
			for _, s := range built {
				_ = s.Close()
			}
		}
	}()

	for _, n := range slices.Sorted(maps.Keys(cfg.Tenants)) {
		t, err := loadTenant(g.ctx, cfg, n, old.tenants[n])
		if err != nil {
			return fmt.Errorf("tenant %q: %w", n, err)
		}
		if t != old.tenants[n] {
			for _, w := range t.warnings {
				g.log.Warn("spec", "tenant", n, "warning", w)
			}
		}
		next.tenants[n] = t
	}
	for _, k := range cfg.Keys {
		var h keyHash
		if _, err := hex.Decode(h[:], []byte(k.SHA256)); err != nil {
			return fmt.Errorf("key %q: %w", k.Name, err)
		}
		next.keys[h] = k.Name
		for _, n := range k.Tenants {
			id, t := grant{h, n}, next.tenants[n]
			if c := old.clients[id]; c != nil && c.from == t && c.key == k.Name {
				next.clients[id] = c
				continue
			}
			if next.clients[id] != nil {
				continue // the tenant is listed twice
			}
			sc := t.server
			sc.Logger = g.log.With("tenant", n, "key", k.Name)
			sc.Recorder = recorder{log: sc.Logger, metrics: g.metrics, tenant: n}
			srv, err := core.NewServer(g.ctx, sc)
			if err != nil {
				return fmt.Errorf("tenant %q: %w", n, err)
			}
			built = append(built, srv)
			next.clients[id] = &client{srv: srv, handler: srv.Handler(), key: k.Name, from: t}
		}
	}

	g.state.Store(next)
	for id, c := range old.clients {
		switch next.clients[id] {
		case c:
		case nil:
			// Revoked: this cuts the client off now. Close itself can wait for a
			// call that is upstream until that call's timeout, so don't wait for it.
			go func() { _ = c.srv.Close() }()
		default:
			time.AfterFunc(g.drain, func() { _ = c.srv.Close() })
		}
	}
	return nil
}

// loadTenant reads and parses a tenant's API, or returns old when nothing it
// is built from has changed.
func loadTenant(ctx context.Context, cfg *Config, n string, old *tenant) (*tenant, error) {
	t := cfg.Tenants[n]
	network, err := t.network()
	if err != nil {
		return nil, err
	}
	secret, err := t.Credential.secret(cfg)
	if err != nil {
		return nil, err
	}
	src := t.Spec
	if !isURL(src) {
		src = cfg.abs(src)
	}
	data, specSum, err := core.FetchSpec(ctx, src, core.NetworkOptions{
		AllowPrivate: t.AllowPrivate, MaxSpecBytes: core.MaxSpecBytes(src, t.Format)})
	if err != nil {
		return nil, fmt.Errorf("reading the spec: %w", err)
	}
	settings, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q %q", settings, specSum, secret))
	if old != nil && old.sum == sum {
		return old, nil
	}

	fields := map[string][]string{}
	for k, o := range t.Tools {
		if len(o.ResponseFields) > 0 {
			fields[string(k)] = o.ResponseFields
		}
	}
	res, err := core.Load(ctx, data, core.LoadOptions{Format: t.Format, Endpoint: t.Endpoint,
		ResponseFields: map[string]map[string][]string{toolset: fields}})
	if err != nil {
		return nil, fmt.Errorf("loading the spec: %w", err)
	}
	sel, err := core.Select(res.Manifest, t.selection(), "")
	if err != nil {
		return nil, fmt.Errorf("selecting tools: %w", err)
	}
	if m := sel.Missing(); len(m) > 0 {
		return nil, fmt.Errorf("the spec has no %s; `plugit-gateway tools` lists what it has", joinKeys(m))
	}
	if len(sel.Tools()) == 0 {
		return nil, errors.New("select matches no tools")
	}
	return &tenant{sum: sum, warnings: slices.Concat(res.Manifest.Warnings, res.Advice), server: core.ServerConfig{
		Name: n, Version: version(), API: n, Toolset: toolset,
		Manifest: res.Manifest, Selected: sel, Mode: t.Mode, Endpoint: t.Endpoint,
		Credentials: t.Credential.source(secret, network), Network: network,
		RateLimit: t.RateLimit, LogArgs: "none",
	}}, nil
}

func joinKeys(keys []model.OpKey) string {
	s := make([]string, len(keys))
	for i, k := range keys {
		s[i] = fmt.Sprintf("%q", k)
	}
	return strings.Join(s, ", ")
}

// ServeHTTP checks the API key, then hands the request to that key's own
// server for the tenant. A tenant the key may not use looks like one that
// doesn't exist.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		_, _ = w.Write([]byte("ok\n"))
		return
	}
	s := g.state.Load()
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	h := sha256.Sum256([]byte(token))
	keyName, ok := s.keys[h]
	if !ok || token == "" || !strings.EqualFold(scheme, "Bearer") {
		g.metrics.authFailure()
		g.log.Warn("unauthorized", "remote", r.RemoteAddr)
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	n, isMCP := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/mcp")
	c := s.clients[grant{h, n}]
	if !isMCP || c == nil {
		g.log.Warn("no such tenant for this key", "key", keyName, "path", r.URL.Path)
		http.NotFound(w, r)
		return
	}
	// The MCP SDK refuses a foreign Host on a loopback listener (DNS
	// rebinding), which would refuse every request from a proxy on this
	// machine. The key check above already stops what that guards against: a
	// web page doesn't have the key.
	r = r.Clone(r.Context())
	r.Host = "localhost"
	c.handler.ServeHTTP(w, r)
}

// recorder logs and counts each call. core has redacted every field.
type recorder struct {
	log     *slog.Logger
	metrics *metrics
	tenant  string
}

func (r recorder) Record(c core.CallRecord) {
	r.metrics.call(r.tenant, c.Tool, c.Outcome, c.Duration)
	r.log.Info("call", "tool", c.Tool, "op", c.Op, "outcome", c.Outcome, "code", c.Code,
		"ms", c.Duration.Milliseconds(), "bytes", c.Bytes, "error", c.Error)
}

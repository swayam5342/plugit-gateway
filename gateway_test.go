package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	core "github.com/swayam5342/plugit-core"
	"github.com/swayam5342/plugit-core/model"
)

// core.Load runs the test binary again as its parse child.
func TestMain(m *testing.M) {
	if core.IsParseChild() {
		os.Exit(core.RunParseChild())
	}
	os.Exit(m.Run())
}

// syncBuffer is a log other goroutines write to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// upstream is a fake API that keeps each request's Authorization.
type upstream struct {
	*httptest.Server
	mu    sync.Mutex
	auths []string
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.auths = append(u.auths, r.Header.Get("Authorization"))
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"film":{"title":"Alien"}},"name":"Rex","owner":"private"}`))
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) last() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.auths) == 0 {
		return ""
	}
	return u.auths[len(u.auths)-1]
}

// fixture is a config folder with two tenants, and two keys: alice may use
// both, bob only pets.
type fixture struct {
	dir, alice, bob string
	up              *upstream
	cfg             Config
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), up: newUpstream(t)}
	for _, n := range []string{"pets.json", "films.graphql"} {
		b, err := os.ReadFile(filepath.Join("testdata", n))
		if err != nil {
			t.Fatal(err)
		}
		f.write(t, n, string(b))
	}
	f.write(t, "token", "pets-token-1\n")
	t.Setenv("FILMS_TOKEN", "films-token")
	var alice, bob Key
	f.alice, alice = testKey(t, "alice", "pets", "films")
	f.bob, bob = testKey(t, "bob", "pets")
	f.cfg = Config{Listen: "127.0.0.1:0", Keys: []Key{alice, bob}, Tenants: map[string]Tenant{
		"pets": {Spec: "pets.json", Endpoint: f.up.URL, AllowPrivate: true,
			Credential: &CredentialConfig{Type: "bearer", File: "token"},
			Tools: map[model.OpKey]ToolOverride{
				"GET /pets/{id}": {Name: "find_pet", ResponseFields: []string{"name"}},
				"POST /pets":     {},
			}},
		"films": {Spec: "films.graphql", Endpoint: f.up.URL, AllowPrivate: true,
			Credential: &CredentialConfig{Type: "bearer", Env: "FILMS_TOKEN"},
			Tools:      map[model.OpKey]ToolOverride{"query film": {ResponseFields: []string{"title"}}}},
	}}
	f.save(t)
	return f
}

func testKey(t *testing.T, name string, tenants ...string) (string, Key) {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := run(t.Context(), []string{"key", name}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	var k Key
	entry := errOut.String()
	entry = entry[strings.Index(entry, "{") : strings.LastIndex(entry, "}")+1]
	if err := json.Unmarshal([]byte(entry), &k); err != nil {
		t.Fatal(err)
	}
	k.Tenants = tenants
	return strings.TrimSpace(out.String()), k
}

func (f *fixture) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) path() string { return filepath.Join(f.dir, "gateway.json") }

func (f *fixture) save(t *testing.T) {
	t.Helper()
	b, err := json.Marshal(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "gateway.json", string(b))
}

func (f *fixture) apply(t *testing.T, g *Gateway) error {
	t.Helper()
	f.save(t)
	cfg, err := readConfig(f.path())
	if err != nil {
		return err
	}
	return g.Apply(cfg)
}

// start serves f's config, and returns the gateway, its URL and its log.
func (f *fixture) start(t *testing.T) (*Gateway, string, *syncBuffer) {
	t.Helper()
	log := &syncBuffer{}
	g := newGateway(t.Context(), slog.New(slog.NewJSONHandler(log, nil)))
	g.drain = 50 * time.Millisecond
	if err := f.apply(t, g); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(g)
	t.Cleanup(func() { ts.CloseClientConnections(); ts.Close() })
	return g, ts.URL, log
}

type keyTransport struct {
	key  string
	base http.RoundTripper
}

func (k keyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+k.key)
	return k.base.RoundTrip(r)
}

func connect(t *testing.T, url, key string, base http.RoundTripper) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: url,
		HTTPClient: &http.Client{Transport: keyTransport{key, base}}}, nil)
	if err == nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return s, err
}

func mustConnect(t *testing.T, url, key string) *mcp.ClientSession {
	t.Helper()
	s, err := connect(t, url, key, http.DefaultTransport)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func call(ctx context.Context, s *mcp.ClientSession, tool string) (string, error) {
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"id": "1"}})
	if err != nil {
		return "", err
	}
	return res.Content[0].(*mcp.TextContent).Text, nil
}

func status(t *testing.T, method, url, auth string, header map[string]string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}

func TestTenantsAreServedToTheirKeys(t *testing.T) {
	f := newFixture(t)
	g, url, log := f.start(t)

	pets := mustConnect(t, url+"/pets/mcp", f.alice)
	list, err := pets.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Equal(names, []string{"find_pet"}) { // read-only is the default mode
		t.Errorf("tools = %v, want find_pet and not the write", names)
	}
	text, err := call(t.Context(), pets, "find_pet")
	if err != nil || !strings.Contains(text, "Rex") || strings.Contains(text, "private") {
		t.Errorf("find_pet = %q, %v; want the name only", text, err)
	}
	if got := f.up.last(); got != "Bearer pets-token-1" {
		t.Errorf("upstream Authorization = %q: the client's key must not reach it, the tenant's token must", got)
	}
	if text, err = call(t.Context(), pets, "addPet"); err == nil {
		t.Errorf("addPet = %q in read-only mode", text)
	}

	films := mustConnect(t, url+"/films/mcp", f.alice)
	if text, err = call(t.Context(), films, "film"); err != nil || !strings.Contains(text, "Alien") {
		t.Errorf("film = %q, %v", text, err)
	}
	if got := f.up.last(); got != "Bearer films-token" {
		t.Errorf("upstream Authorization = %q", got)
	}

	out := log.String()
	if !strings.Contains(out, `"tenant":"pets","key":"alice","tool":"find_pet"`) {
		t.Errorf("no call record that names the tenant, key and tool:\n%s", out)
	}
	for _, secret := range []string{f.alice, "pets-token-1", "films-token"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log holds the secret %q", secret)
		}
	}
	rec := httptest.NewRecorder()
	g.metrics.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	for _, want := range []string{
		`plugit_gateway_call_duration_seconds_count{tenant="pets",tool="find_pet",outcome="ok"} 1`,
		`plugit_gateway_call_duration_seconds_count{tenant="films",tool="film",outcome="ok"} 1`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("metrics lack %s:\n%s", want, rec.Body)
		}
	}
}

// A write in confirm-writes mode asks the client's user, through the gateway.
func TestConfirmedWrite(t *testing.T) {
	f := newFixture(t)
	pets := f.cfg.Tenants["pets"]
	pets.Mode = core.ModeConfirmWrites
	f.cfg.Tenants["pets"] = pets
	_, url, _ := f.start(t)
	answer := "decline"
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: answer, Content: map[string]any{"confirm": true}}, nil
		}})
	s, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: url + "/pets/mcp",
		HTTPClient: &http.Client{Transport: keyTransport{f.alice, http.DefaultTransport}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	add := func() string {
		res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "addPet", Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	if text := add(); !strings.Contains(text, "declined") || f.up.last() != "" {
		t.Errorf("declined write = %q, upstream saw %q", text, f.up.last())
	}
	answer = "accept"
	if text := add(); !strings.Contains(text, "Rex") {
		t.Errorf("accepted write = %q", text)
	}
}

func TestAccess(t *testing.T) {
	f := newFixture(t)
	_, url, _ := f.start(t)
	for _, tc := range []struct {
		name, path, auth string
		want             int
	}{
		{"health needs no key", "/healthz", "", 200},
		{"no key", "/pets/mcp", "", 401},
		{"unknown key", "/pets/mcp", "Bearer pgw_wrong", 401},
		{"empty key", "/pets/mcp", "Bearer ", 401},
		{"key in another scheme", "/pets/mcp", "Basic " + f.bob, 401},
		{"unknown tenant without a key", "/nope/mcp", "", 401},
		{"tenant of another key", "/films/mcp", "Bearer " + f.bob, 404},
		{"unknown tenant", "/nope/mcp", "Bearer " + f.bob, 404},
		{"not the MCP path", "/pets", "Bearer " + f.bob, 404},
	} {
		if got := status(t, http.MethodPost, url+tc.path, tc.auth, nil); got != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A key can't use a session another key opened, even on the same tenant.
func TestSessionsBelongToOneKey(t *testing.T) {
	f := newFixture(t)
	_, url, _ := f.start(t)
	id := mustConnect(t, url+"/pets/mcp", f.alice).ID()
	if id == "" {
		t.Skip("the client negotiated a protocol without sessions")
	}
	if got := status(t, http.MethodPost, url+"/pets/mcp", "Bearer "+f.alice, map[string]string{"Mcp-Session-Id": id}); got != 200 {
		t.Errorf("own session: status = %d, want 200", got)
	}
	if got := status(t, http.MethodPost, url+"/pets/mcp", "Bearer "+f.bob, map[string]string{"Mcp-Session-Id": id}); got != 404 {
		t.Errorf("another key's session: status = %d, want 404", got)
	}
}

// hostTransport sends a proxy's public Host.
type hostTransport struct{}

func (hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = "mcp.example.test"
	return http.DefaultTransport.RoundTrip(r)
}

func TestProxyOnTheSameMachine(t *testing.T) {
	f := newFixture(t)
	_, url, _ := f.start(t)
	s, err := connect(t, url+"/pets/mcp", f.alice, hostTransport{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t.Context(), s, "find_pet"); err != nil {
		t.Error(err)
	}
}

func TestReload(t *testing.T) {
	f := newFixture(t)
	g, url, _ := f.start(t)
	alice, bob := mustConnect(t, url+"/pets/mcp", f.alice), mustConnect(t, url+"/pets/mcp", f.bob)

	// A config that can't be loaded changes nothing.
	pets := f.cfg.Tenants["pets"]
	broken := pets
	broken.Tools = map[model.OpKey]ToolOverride{"GET /nope": {}}
	f.cfg.Tenants["pets"] = broken
	if err := f.apply(t, g); err == nil || !strings.Contains(err.Error(), `"GET /nope"`) {
		t.Fatalf("err = %v, want one that names the missing tool", err)
	}
	if _, err := call(t.Context(), bob, "find_pet"); err != nil {
		t.Fatalf("after a failed reload: %v", err)
	}

	// Revoking bob ends his session and leaves alice's.
	f.cfg.Tenants["pets"] = pets
	keys := f.cfg.Keys
	f.cfg.Keys = keys[:1]
	if err := f.apply(t, g); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t.Context(), bob, "find_pet"); err == nil {
		t.Error("a revoked key still makes calls")
	}
	if got := status(t, http.MethodPost, url+"/pets/mcp", "Bearer "+f.bob, nil); got != 401 {
		t.Errorf("revoked key: status = %d, want 401", got)
	}
	if _, err := call(t.Context(), alice, "find_pet"); err != nil {
		t.Errorf("an unchanged key lost its session: %v", err)
	}

	// A rotated secret file is used from the next connection on.
	f.write(t, "token", "pets-token-2\n")
	if err := f.apply(t, g); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t.Context(), mustConnect(t, url+"/pets/mcp", f.alice), "find_pet"); err != nil {
		t.Fatal(err)
	}
	if got := f.up.last(); got != "Bearer pets-token-2" {
		t.Errorf("upstream Authorization = %q, want the rotated token", got)
	}
}

// Revoking a key also cuts a stream it already holds open.
func TestRevokeCutsOpenStreams(t *testing.T) {
	f := newFixture(t)
	g, url, _ := f.start(t)
	id := mustConnect(t, url+"/pets/mcp", f.bob).ID()
	if id == "" {
		t.Skip("the client negotiated a protocol without sessions")
	}
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer slow.Close()
	defer close(release)
	pets := f.cfg.Tenants["pets"]
	pets.Endpoint = slow.URL
	f.cfg.Tenants["pets"] = pets
	if err := f.apply(t, g); err != nil {
		t.Fatal(err)
	}
	s := mustConnect(t, url+"/pets/mcp", f.bob)
	done := make(chan error, 1)
	go func() {
		text, err := call(context.WithoutCancel(t.Context()), s, "find_pet")
		if err == nil && !strings.Contains(text, "find_pet:") {
			t.Errorf("the call succeeded: %q", text)
		}
		done <- err
	}()
	time.Sleep(200 * time.Millisecond) // let the call reach the upstream
	f.cfg.Keys = f.cfg.Keys[:1]
	start := time.Now()
	if err := f.apply(t, g); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the reload waited %s for the revoked key's call", d)
	}
	select {
	case err := <-done:
		t.Logf("the cut call ended with: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the revoked key's call is still open")
	}
}

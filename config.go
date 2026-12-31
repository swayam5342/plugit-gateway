package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	core "github.com/swayam5342/plugit-core"
	"github.com/swayam5342/plugit-core/model"
)

// Config is the gateway's config file. Relative paths in it are relative to
// the file's own folder. Secrets never go in it: it names where they are.
type Config struct {
	Listen      string            `json:"listen"`       // "" is 127.0.0.1:8080
	AdminListen string            `json:"admin_listen"` // metrics; "" is off
	TLS         *TLSFiles         `json:"tls"`
	BehindProxy bool              `json:"behind_proxy"` // a proxy in front does TLS
	Keys        []Key             `json:"keys"`
	Tenants     map[string]Tenant `json:"tenants"`

	path string
}

// TLSFiles are PEM files. A renewed certificate is picked up on reload.
type TLSFiles struct {
	Cert string `json:"cert"`
	Key  string `json:"key"`
}

// Key is one client's API key, kept only as its SHA-256. A key is 256 random
// bits, so a plain hash can't be guessed back.
type Key struct {
	Name    string   `json:"name"`
	SHA256  string   `json:"sha256"`
	Tenants []string `json:"tenants"`
}

// Tenant is one upstream API and the tools served from it.
type Tenant struct {
	Spec          string                       `json:"spec"`   // a file or an http(s) URL
	Format        string                       `json:"format"` // "" detects it
	Endpoint      string                       `json:"endpoint"`
	Mode          core.Mode                    `json:"mode"`       // "" is read-only
	RateLimit     string                       `json:"rate_limit"` // for each key
	Credential    *CredentialConfig            `json:"credential"`
	Tools         map[model.OpKey]ToolOverride `json:"tools"`
	Select        Filter                       `json:"select"`
	AllowPrivate  bool                         `json:"allow_private"`
	AllowInsecure bool                         `json:"allow_insecure"`
	Timeout       string                       `json:"timeout"` // "" is 30s
}

// ToolOverride changes one tool; empty fields keep the generated value.
type ToolOverride struct {
	Name           string      `json:"name"`
	Description    string      `json:"description"`
	Policy         core.Policy `json:"policy"`
	RateLimit      string      `json:"rate_limit"`
	ResponseFields []string    `json:"response_fields"`
}

// Filter narrows the listed tools, or picks from the whole API when none are
// listed.
type Filter struct {
	Tags    []string `json:"tags"`
	Methods []string `json:"methods"`
	Safety  []string `json:"safety"`
}

// CredentialConfig is what the gateway sends upstream. The secret (the client
// secret for oauth) comes from Env or File.
type CredentialConfig struct {
	Type     string   `json:"type"` // bearer, header, query, basic or oauth
	Env      string   `json:"env"`
	File     string   `json:"file"`
	Header   string   `json:"header"`
	Param    string   `json:"param"`
	TokenURL string   `json:"token_url"`
	ClientID string   `json:"client_id"`
	Scopes   []string `json:"scopes"`
}

// name is a tenant or key name: one lowercase URL path segment, safe in logs.
var name = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

const nameRule = "must be 1-63 of a-z, 0-9, _ and -, starting with a letter or digit"

func readConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path) // #nosec G304 G703 -- the operator's own config file
	if err != nil {
		return nil, err
	}
	c := &Config{path: path}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // a misspelt setting must not be ignored
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: extra data after the config", path)
	}
	c.Listen = cmp.Or(c.Listen, "127.0.0.1:8080")
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s:\n%w", path, err)
	}
	return c, nil
}

// validate reports every problem at once.
func (c *Config) validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	loopback, err := isLoopback(c.Listen)
	switch {
	case err != nil:
		bad("listen: %w", err)
	case c.TLS == nil && !c.BehindProxy && !loopback:
		bad("listen: %s is reachable from other machines and would take API keys in plain text: set tls, or behind_proxy if a proxy in front does TLS", c.Listen)
	}
	if c.TLS != nil && (c.TLS.Cert == "" || c.TLS.Key == "") {
		bad("tls: cert and key are both required")
	}
	if c.AdminListen != "" {
		if _, err := isLoopback(c.AdminListen); err != nil {
			bad("admin_listen: %w", err)
		}
	}
	if len(c.Keys) == 0 {
		bad("keys: none, so nobody could connect; make one with `plugit-gateway key NAME`")
	}
	names, hashes := map[string]bool{}, map[string]bool{}
	for i, k := range c.Keys {
		at := fmt.Sprintf("keys[%d]", i)
		if !name.MatchString(k.Name) {
			bad("%s: name %s", at, nameRule)
		} else {
			at = fmt.Sprintf("key %q", k.Name)
		}
		if names[k.Name] {
			bad("%s: the name is used twice", at)
		}
		if h, err := hex.DecodeString(k.SHA256); err != nil || len(h) != 32 {
			bad("%s: sha256 must be 64 hex digits; make one with `plugit-gateway key NAME`", at)
		} else if hashes[strings.ToLower(k.SHA256)] {
			bad("%s: another entry has the same key", at)
		}
		names[k.Name], hashes[strings.ToLower(k.SHA256)] = true, true
		if len(k.Tenants) == 0 {
			bad("%s: tenants is empty, so the key opens nothing", at)
		}
		for _, t := range k.Tenants {
			if _, ok := c.Tenants[t]; !ok {
				bad("%s: no tenant is named %q", at, t)
			}
		}
	}
	if len(c.Tenants) == 0 {
		bad("tenants: none")
	}
	for _, n := range slices.Sorted(maps.Keys(c.Tenants)) {
		if !name.MatchString(n) {
			bad("tenant %q: the name %s", n, nameRule)
		}
		t := c.Tenants[n]
		if err := t.validate(); err != nil {
			bad("tenant %q: %w", n, err)
		}
	}
	return errors.Join(errs...)
}

// validate checks what core only finds out later, or not at all.
func (t Tenant) validate() error {
	var errs []error
	if t.Spec == "" || t.Endpoint == "" {
		errs = append(errs, errors.New("spec and endpoint are both required"))
	}
	if err := core.CheckMode(t.Mode); err != nil {
		errs = append(errs, err)
	}
	if t.RateLimit != "" {
		if err := core.CheckRate(t.RateLimit); err != nil {
			errs = append(errs, fmt.Errorf("rate_limit: %w", err))
		}
	}
	if len(t.Tools) == 0 && len(t.Select.Tags)+len(t.Select.Methods)+len(t.Select.Safety) == 0 {
		errs = append(errs, errors.New("list tools, or pick them with select"))
	}
	if _, err := t.network(); err != nil {
		errs = append(errs, err)
	}
	if c := t.Credential; c != nil && (c.Env == "") == (c.File == "") {
		errs = append(errs, errors.New("credential: set one of env and file"))
	}
	return errors.Join(errs...)
}

func (t Tenant) network() (core.NetworkOptions, error) {
	o := core.NetworkOptions{AllowPrivate: t.AllowPrivate, AllowInsecure: t.AllowInsecure}
	if t.Timeout != "" {
		d, err := time.ParseDuration(t.Timeout)
		if err != nil || d <= 0 {
			return o, errors.New(`timeout must be a positive duration such as "10s"`)
		}
		o.Timeout = d
	}
	return o, nil
}

func (t Tenant) selection() core.Selection {
	s := core.Selection{IncludeTags: t.Select.Tags, Methods: t.Select.Methods, Safety: t.Select.Safety}
	if len(t.Tools) > 0 {
		s.Tools = make(map[model.OpKey]core.Override, len(t.Tools))
		for k, o := range t.Tools {
			s.Tools[k] = core.Override{Name: o.Name, Description: o.Description, Policy: o.Policy,
				RateLimit: o.RateLimit, ResponseFields: o.ResponseFields}
		}
	}
	return s
}

// secret reads the credential's secret, or "" when there is no credential.
func (c *CredentialConfig) secret(cfg *Config) (string, error) {
	switch {
	case c == nil:
		return "", nil
	case c.File != "":
		b, err := os.ReadFile(cfg.abs(c.File)) // #nosec G304 G703 -- a path from the operator's config
		if err != nil {
			return "", fmt.Errorf("credential: %w", err)
		}
		if s := strings.TrimRight(string(b), "\r\n"); s != "" {
			return s, nil
		}
		return "", fmt.Errorf("credential: %s is empty", c.File)
	}
	if s := os.Getenv(c.Env); s != "" {
		return s, nil
	}
	return "", fmt.Errorf("credential: environment variable %s is not set", c.Env)
}

// source is the credential as core takes it.
func (c *CredentialConfig) source(secret string, network core.NetworkOptions) core.CredentialSource {
	switch {
	case c == nil:
		return nil
	case c.Type == "oauth":
		return core.OAuthCredentials(core.OAuthConfig{Flow: "client_credentials", TokenURL: c.TokenURL,
			ClientID: c.ClientID, ClientSecret: secret, Scopes: c.Scopes, Network: network})
	}
	return staticCredential{Type: c.Type, Header: c.Header, Param: c.Param, Secret: secret}
}

type staticCredential core.Credential

func (s staticCredential) Credential(context.Context) (core.Credential, error) {
	return core.Credential(s), nil
}

func (c *Config) abs(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(filepath.Dir(c.path), path)
}

func isURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// files are the local files the config depends on, itself included.
func (c *Config) files() []string {
	out := []string{c.path}
	if c.TLS != nil {
		out = append(out, c.abs(c.TLS.Cert), c.abs(c.TLS.Key))
	}
	for _, n := range slices.Sorted(maps.Keys(c.Tenants)) {
		t := c.Tenants[n]
		if !isURL(t.Spec) {
			out = append(out, c.abs(t.Spec))
		}
		if t.Credential != nil && t.Credential.File != "" {
			out = append(out, c.abs(t.Credential.File))
		}
	}
	return out
}

// isLoopback reports whether addr only listens on this machine.
func isLoopback(addr string) (bool, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, err
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback(), nil
}

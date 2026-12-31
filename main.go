// Command plugit-gateway serves many APIs as MCP servers from one place: each
// tenant is an API at /{tenant}/mcp, and each client has its own API key.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"syscall"
	"text/tabwriter"
	"time"

	core "github.com/swayam5342/plugit-core"
)

const usage = `plugit-gateway serves many APIs as MCP servers, with an API key per client.

  plugit-gateway serve [-config gateway.json] [-reload 10s]
  plugit-gateway check [-config gateway.json]      load everything, then list what each tenant serves
  plugit-gateway tools [-format F] [-allow-private] SPEC   list the tools in an API description
  plugit-gateway key NAME                          make an API key
  plugit-gateway version
`

func main() {
	// The parse-child hook comes first: core.Load runs this program again to
	// parse each untrusted spec.
	if core.IsParseChild() {
		os.Exit(core.RunParseChild())
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	switch {
	case errors.Is(err, flag.ErrHelp):
	case errors.Is(err, errUsage):
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, "plugit-gateway:", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("usage")

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	parse := func(positional int) error {
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != positional {
			return errUsage
		}
		return nil
	}
	switch args[0] {
	case "serve":
		config := fs.String("config", "gateway.json", "config file")
		every := fs.Duration("reload", 10*time.Second, "how often to look for changed files")
		if err := parse(0); err != nil {
			return err
		}
		if *every <= 0 {
			return errors.New("-reload must be positive")
		}
		return serve(ctx, *config, *every, slog.New(slog.NewJSONHandler(stderr, nil)), nil)
	case "check":
		config := fs.String("config", "gateway.json", "config file")
		if err := parse(0); err != nil {
			return err
		}
		return check(ctx, *config, stdout, stderr)
	case "tools":
		format := fs.String("format", "", "the description's format; detected when empty")
		private := fs.Bool("allow-private", false, "allow a SPEC URL on a private address")
		if err := parse(1); err != nil {
			return err
		}
		return listTools(ctx, fs.Arg(0), *format, *private, stdout)
	case "key":
		if err := parse(1); err != nil {
			return err
		}
		return makeKey(fs.Arg(0), stdout, stderr)
	case "version":
		_, err := fmt.Fprintln(stdout, version())
		return err
	case "help", "-h", "-help", "--help":
		_, err := fmt.Fprint(stdout, usage)
		return err
	}
	return errUsage
}

func check(ctx context.Context, path string, stdout, stderr io.Writer) error {
	cfg, err := readConfig(path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g := newGateway(ctx, slog.New(slog.NewTextHandler(stderr, nil)))
	if err := g.Apply(cfg); err != nil {
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	tenants := g.state.Load().tenants
	for _, n := range slices.Sorted(maps.Keys(tenants)) {
		t := tenants[n]
		for _, tool := range t.server.Selected.Tools() {
			decision, _ := core.Decide(tool.Safety, t.server.Mode, cfg.Tenants[n].Tools[tool.Key].Policy)
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", n, tool.Name, tool.Key, decision)
		}
	}
	return w.Flush()
}

func listTools(ctx context.Context, src, format string, private bool, stdout io.Writer) error {
	data, _, err := core.FetchSpec(ctx, src, core.NetworkOptions{AllowPrivate: private, MaxSpecBytes: core.MaxSpecBytes(src, format)})
	if err != nil {
		return err
	}
	res, err := core.Load(ctx, data, core.LoadOptions{Format: format})
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	for _, t := range res.Manifest.Tools {
		fmt.Fprintf(w, "%s\t%s\t%s\n", t.Key, t.Safety, t.Name)
	}
	return w.Flush()
}

// makeKey prints a new key once, on stdout, and its config entry on stderr.
func makeKey(n string, stdout, stderr io.Writer) error {
	if !name.MatchString(n) {
		return errors.New("the key's name " + nameRule)
	}
	var b [32]byte
	_, _ = rand.Read(b[:]) // never fails: see crypto/rand
	key := "pgw_" + base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(key))
	entry, err := json.Marshal(Key{Name: n, SHA256: hex.EncodeToString(sum[:]), Tenants: []string{}})
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Give the client this key; it can't be shown again. Add this to \"keys\" and fill in tenants:\n%s\n\n", entry)
	_, err = fmt.Fprintln(stdout, key)
	return err
}

// buildVersion is set by the Docker build, which has no module version.
var buildVersion string

// version is what this was built from.
func version() string {
	if buildVersion != "" {
		return buildVersion
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "devel"
}

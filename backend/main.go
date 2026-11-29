// transmission-ui backend: serves the built UI, terminates OIDC against
// Authelia, and proxies RPC to the daemon with its basic auth attached.
package main

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"time"
	_ "time/tzdata" // the distroless image ships no zoneinfo; TZ from .env must load anyway

	"github.com/trick77/ship/kit/auth"
	"github.com/trick77/ship/kit/httpx"
	"github.com/trick77/ship/kit/logging"
	kitrun "github.com/trick77/ship/kit/run"
	"github.com/trick77/ship/kit/version"
	"github.com/trick77/transmission-ui/backend/internal/config"
	"github.com/trick77/transmission-ui/backend/internal/httpapi"
	"github.com/trick77/transmission-ui/backend/internal/orphans"
	"github.com/trick77/transmission-ui/backend/internal/proxy"
)

// make fe-build and the Containerfile put the Vite build here before `go build`.
//
//go:embed all:dist
var distFS embed.FS

func main() {
	// The runtime image is distroless: no shell, no wget, so the container
	// healthcheck re-executes this binary instead.
	if len(os.Args) > 1 && os.Args[1] == "-healthcheck" {
		os.Exit(healthcheck())
	}
	if err := run(context.Background()); err != nil {
		slog.Error("startup", logging.Err(err))
		os.Exit(1)
	}
}

// run serves until parent ends or a shutdown signal arrives.
func run(parent context.Context) error {
	// Ctrl-C or SIGTERM during startup (a slow OIDC discovery) ends it too,
	// not only the server after it.
	ctx, stop := kitrun.Context(parent)
	defer stop()
	cfg, cfgErr := config.Load()
	// Logging first, so the config faults go out in the configured shape; a bad LOG_LEVEL joins them, so every
	// fault is listed at once.
	log, err := logging.Setup(logging.Options{Level: os.Getenv("LOG_LEVEL")})
	if err != nil {
		return errors.Join(err, cfgErr)
	}
	if cfgErr != nil {
		return cfgErr
	}
	ui, err := fs.Sub(distFS, "dist")
	if err != nil {
		return err
	}
	pc := proxy.Config{Upstream: cfg.RPCUpstream, User: cfg.RPCUser, Pass: cfg.RPCPass, Log: log}
	rpc, err := proxy.New(pc)
	if err != nil {
		return err
	}
	ready, err := proxy.Ready(pc)
	if err != nil {
		return err
	}

	var oidc httpapi.OIDC
	if cfg.AuthMode == config.AuthModeOIDC {
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if oidc, err = auth.NewOIDC(dctx, httpapi.OIDCConfig(cfg)); err != nil {
			// A stop asked for during discovery is a clean exit, not a failed start.
			// ctx alone decides: go-oidc wraps some failures with %v, which
			// drops context.Canceled from the chain.
			if ctx.Err() != nil {
				log.Info("stopped during oidc discovery")
				return nil
			}
			return err
		}
	}
	if cfg.LeftoverPublicURL {
		log.Warn("BACKEND_PUBLIC_URL is no longer read: set PUBLIC_FQDN (and BACKEND_BASE_PATH for a path prefix) and remove it")
	}
	if cfg.LeftoverOIDCRedirectURL {
		log.Warn("BACKEND_OIDC_REDIRECT_URL is no longer read: the redirect URL is always https://<PUBLIC_FQDN><BACKEND_BASE_PATH>/api/auth/callback; remove it")
	}
	if cfg.GeneratedSessionSecret {
		log.Warn("BACKEND_SESSION_SECRET is unset: generated a per-process one, so every restart signs everyone out")
	}
	sessions, err := httpapi.NewSessions(cfg)
	if err != nil {
		return err
	}
	srv, err := httpapi.New(cfg, oidc, sessions, rpc, ui, log, httpx.Check{Name: "transmission", Run: ready})
	if err != nil {
		return err
	}
	if len(cfg.DataRoots) > 0 {
		svc, err := orphans.New(orphans.Options{Roots: cfg.DataRoots, DaemonConfig: cfg.DaemonConfig,
			Upstream: cfg.RPCUpstream, User: cfg.RPCUser, Pass: cfg.RPCPass, Log: log})
		if err != nil {
			return err
		}
		srv.SetOrphans(svc.Handler())
		log.Info("orphan finder on", "roots", len(cfg.DataRoots), "config", cfg.DaemonConfig.Daemon)
	}

	log.Info("listening", "addr", cfg.Addr, "version", version.String(), "auth", cfg.AuthMode, "upstream", cfg.RPCUpstream)
	return httpx.Serve(ctx, httpx.NewServer(cfg.Addr, srv.Handler()), 10*time.Second)
}

// healthcheck probes the local listener's liveness route. The daemon upstream
// is deliberately not probed (that is /readyz), so a daemon restart does not
// mark the UI unhealthy. Only the address and the mount point are read: a full
// config.Load() here would fail on every unset secret the probe never needs.
func healthcheck() int {
	addr := os.Getenv("BACKEND_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	// Under a base path the probe routes live under it too, so probing the
	// root would report every prefixed deployment as unhealthy. A malformed
	// one stops the app from starting at all; probe the root then.
	base := os.Getenv("BACKEND_BASE_PATH")
	if !config.ValidBasePath(base) {
		base = ""
	}
	return httpx.Healthcheck(httpx.LocalURL(addr, base+"/healthz"))
}

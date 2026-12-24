package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trick77/ship/kit/logging"
)

// The container healthcheck probes the liveness route under the app's own
// mount point: 2xx only (a redirect means the probe is misrouted), and no
// listener at all is unhealthy too.
func TestHealthcheck(t *testing.T) {
	cases := []struct {
		name     string
		basePath string
		path     string
		status   int
		want     int
	}{
		{"ok", "", "/healthz", http.StatusOK, 0},
		{"redirect is misrouted", "", "/healthz", http.StatusFound, 1},
		{"not mounted here", "", "/healthz", http.StatusNotFound, 1},
		{"under a base path", "/transmission", "/transmission/healthz", http.StatusOK, 0},
		// The app refuses to start on a malformed base path; the probe
		// falls back to the root rather than building a junk URL.
		{"malformed base path", "transmission/", "/healthz", http.StatusOK, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				if tc.status == http.StatusFound {
					http.Redirect(w, r, "/login", tc.status)
					return
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			// ":port", as BACKEND_ADDR is usually written: probed on loopback.
			_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
			t.Setenv("BACKEND_ADDR", ":"+port)
			t.Setenv("BACKEND_BASE_PATH", tc.basePath)

			if got := healthcheck(); got != tc.want {
				t.Fatalf("healthcheck() = %d, want %d", got, tc.want)
			}
			if gotPath != tc.path {
				t.Fatalf("probed %q, want %q", gotPath, tc.path)
			}
		})
	}
}

// Port 0 never accepts a connection; a closed httptest port could be rebound by
// a parallel test.
func TestHealthcheckNoListener(t *testing.T) {
	t.Setenv("BACKEND_ADDR", ":0")
	t.Setenv("BACKEND_BASE_PATH", "")

	if got := healthcheck(); got != 1 {
		t.Fatalf("healthcheck() = %d, want 1", got)
	}
}

// A bad LOG_LEVEL stops the start instead of logging at a silent default.
func TestRunRejectsUnknownLogLevel(t *testing.T) {
	t.Setenv("LOG_LEVEL", "verbose")
	if err := run(t.Context()); err == nil {
		t.Fatal("want an error for LOG_LEVEL=verbose")
	}
}

// A bad LOG_LEVEL does not hide the config faults: one start lists them all.
func TestRunJoinsLogLevelAndConfigFaults(t *testing.T) {
	t.Setenv("LOG_LEVEL", "verbose")
	t.Setenv("PUBLIC_FQDN", "")
	t.Setenv("BACKEND_AUTH_MODE", "form")
	err := run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "verbose") || !strings.Contains(err.Error(), "PUBLIC_FQDN") {
		t.Fatalf("want the LOG_LEVEL and PUBLIC_FQDN faults together, got %v", err)
	}
}

// The log collector reads every line as ECS JSON, the one about a bad LOG_LEVEL
// included.
func TestRunLogsBadLevelAsECS(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stderr, logger := os.Stderr, slog.Default()
	os.Stderr = f
	defer func() {
		os.Stderr = stderr
		slog.SetDefault(logger)
	}()
	t.Setenv("LOG_LEVEL", "verbose")
	runErr := run(t.Context())
	slog.Error("startup", logging.Err(runErr))

	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	var line map[string]any
	if err := json.Unmarshal(out, &line); err != nil {
		t.Fatalf("not one JSON line: %v: %s", err, out)
	}
	if line["service.name"] != "transmission-ui" || !strings.Contains(fmt.Sprint(line["error.message"]), "verbose") {
		t.Fatalf("want the service and the fault on the line, got %s", out)
	}
}

// runLogged runs the app in form mode on addr and returns its log lines. onLine
// sees each one as it is written.
func runLogged(t *testing.T, addr string, onLine func(msg string, stop func())) ([]string, error) {
	t.Helper()
	if _, err := fs.Stat(distFS, "dist/index.html"); err != nil {
		t.Skip("no UI bundle in dist: make fe-build")
	}
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("BACKEND_ADDR", addr)
	t.Setenv("PUBLIC_FQDN", "127.0.0.1:8080")
	t.Setenv("BACKEND_AUTH_MODE", "form")
	t.Setenv("TRANSMISSION_USER", "user")
	t.Setenv("TRANSMISSION_PASSWORD", "pass")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stderr, logger := os.Stderr, slog.Default()
	os.Stderr = w
	defer func() {
		os.Stderr = stderr
		slog.SetDefault(logger)
	}()
	// The timeout only guards against a hang.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := run(ctx)
		_ = w.Close()
		done <- err
	}()
	var msgs []string
	for sc := bufio.NewScanner(r); sc.Scan(); {
		var line struct {
			Message string `json:"message"`
			Service string `json:"service.name"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil || line.Service != "transmission-ui" {
			t.Errorf("not an ECS line of this service: %s", sc.Text())
		}
		msgs = append(msgs, line.Message)
		onLine(line.Message, cancel)
	}
	return msgs, <-done
}

func TestRunLogsStartAndStop(t *testing.T) {
	msgs, err := runLogged(t, "127.0.0.1:0", func(msg string, stop func()) {
		if msg == "started" {
			stop()
		}
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := len(msgs); n < 2 || msgs[n-2] != "started" || msgs[n-1] != "stopped" {
		t.Fatalf("want started, then stopped as the last line, got %q", msgs)
	}
}

// A taken port is a failed start: no line may claim the app came up.
func TestRunPortTakenLogsNoStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	msgs, err := runLogged(t, ln.Addr().String(), func(string, func()) {})
	if err == nil {
		t.Fatal("want an error for a taken port")
	}
	if slices.Contains(msgs, "started") || slices.Contains(msgs, "stopped") {
		t.Fatalf("a failed start logged %q", msgs)
	}
}

// Config faults surface from run, all at once.
func TestRunRejectsBadConfig(t *testing.T) {
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("PUBLIC_FQDN", "")
	t.Setenv("BACKEND_AUTH_MODE", "form")
	if err := run(t.Context()); err == nil {
		t.Fatal("want a config error")
	}
}

// Shutdown during OIDC discovery ends the start at once and cleanly, not
// after oidcDiscoveryTimeout.
func TestRunStopsDuringDiscovery(t *testing.T) {
	asked := make(chan struct{}, 1)
	idp := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case asked <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer idp.Close()
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("PUBLIC_FQDN", "127.0.0.1:8080")
	t.Setenv("BACKEND_AUTH_MODE", "oidc")
	t.Setenv("BACKEND_SESSION_SECRET", strings.Repeat("s", 32))
	t.Setenv("BACKEND_OIDC_ISSUER", idp.URL)
	t.Setenv("BACKEND_OIDC_CLIENT_ID", "tmui")
	t.Setenv("BACKEND_OIDC_CLIENT_SECRET", "secret")
	t.Setenv("BACKEND_OIDC_REDIRECT_URL", "http://127.0.0.1:8080/api/auth/callback")
	t.Setenv("TRANSMISSION_USER", "user")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-asked:
			cancel()
		case <-ctx.Done():
		}
	}()
	start := time.Now()
	if err := run(ctx); err != nil {
		t.Fatalf("want a clean stop, got %v", err)
	}
	// run hides a discovery that ignored the stop: it waits out the timeout,
	// then still returns nil. Only the time tells, so the limit sits just below.
	if d := time.Since(start); d > oidcDiscoveryTimeout-5*time.Second {
		t.Fatalf("run took %v, it waited out the discovery timeout", d)
	}
}

// A shutdown before the listener is up is a clean stop. Needs the built UI
// (make fe-build), which the gate builds before the tests.
func TestRunStopsCleanly(t *testing.T) {
	if _, err := fs.Stat(distFS, "dist/index.html"); err != nil {
		t.Skip("no UI bundle in dist: make fe-build")
	}
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("BACKEND_ADDR", "127.0.0.1:0")
	t.Setenv("PUBLIC_FQDN", "127.0.0.1:8080")
	t.Setenv("BACKEND_AUTH_MODE", "form")
	t.Setenv("TRANSMISSION_USER", "user")
	t.Setenv("TRANSMISSION_PASSWORD", "pass")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}
}

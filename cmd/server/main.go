// Copyright 2024-2026 Solace Corporation. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Keep SSL_CERT_FILE and SSL_CERT_DIR from replacing the system roots on macOS
// and Windows, the default since Go 1.27: an operator who points SSL_CERT_FILE
// at a private CA would lose trust in public CAs.
//
//go:debug x509sslcertoverrideplatform=0

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/SolaceProducts/solace-broker-mcp/internal/auth"
	"github.com/SolaceProducts/solace-broker-mcp/internal/authz"
	"github.com/SolaceProducts/solace-broker-mcp/internal/banner"
	"github.com/SolaceProducts/solace-broker-mcp/internal/composite"
	"github.com/SolaceProducts/solace-broker-mcp/internal/composite/definitions"
	_ "github.com/SolaceProducts/solace-broker-mcp/internal/composite/postprocess/handlers" // register handlers via init()
	"github.com/SolaceProducts/solace-broker-mcp/internal/config"
	"github.com/SolaceProducts/solace-broker-mcp/internal/defaults"
	"github.com/SolaceProducts/solace-broker-mcp/internal/idpclient"
	"github.com/SolaceProducts/solace-broker-mcp/internal/middleware/recovery"
	"github.com/SolaceProducts/solace-broker-mcp/internal/oauth/cache"
	"github.com/SolaceProducts/solace-broker-mcp/internal/observability/audit"
	"github.com/SolaceProducts/solace-broker-mcp/internal/observability/correlation"
	"github.com/SolaceProducts/solace-broker-mcp/internal/observability/health"
	"github.com/SolaceProducts/solace-broker-mcp/internal/observability/hooks"
	"github.com/SolaceProducts/solace-broker-mcp/internal/observability/metrics"
	"github.com/SolaceProducts/solace-broker-mcp/internal/observability/panics"
	"github.com/SolaceProducts/solace-broker-mcp/internal/observability/resource"
	"github.com/SolaceProducts/solace-broker-mcp/internal/observability/tracing"
	"github.com/SolaceProducts/solace-broker-mcp/internal/semp"
	"github.com/SolaceProducts/solace-broker-mcp/internal/semp/sempv2"
	"github.com/SolaceProducts/solace-broker-mcp/internal/semp/sempv2/specs"
	"github.com/SolaceProducts/solace-broker-mcp/internal/tokenexchange"
	"github.com/SolaceProducts/solace-broker-mcp/internal/tools"
	"github.com/SolaceProducts/solace-broker-mcp/internal/tools/queuemetrics"
	"github.com/SolaceProducts/solace-broker-mcp/internal/tools/sempv1/brokerstatus"
	"github.com/SolaceProducts/solace-broker-mcp/internal/tools/sempv1/discardstats"
	"github.com/SolaceProducts/solace-broker-mcp/internal/tools/sempv1/redundancy"
	"github.com/SolaceProducts/solace-broker-mcp/internal/version"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	"gopkg.in/yaml.v3"
)

// redactedKeys are attribute-key substrings that trigger [REDACTED] replacement
// in slog output. Case-insensitive substring match — see redactSecretAttr.
var redactedKeys = []string{"password", "token", "secret", "authorization", "credential", "api_key", "private_key"}

// redactSecretAttr is the slog.HandlerOptions.ReplaceAttr filter used by
// newSlogHandler. Any attribute whose key (lowercased) contains one of
// redactedKeys has its value replaced with [REDACTED].
func redactSecretAttr(_ []string, a slog.Attr) slog.Attr {
	key := strings.ToLower(a.Key)
	for _, r := range redactedKeys {
		if strings.Contains(key, r) {
			a.Value = slog.StringValue("[REDACTED]")
			return a
		}
	}
	return a
}

// newSlogHandler creates a slog handler with the ReplaceAttr safety net that
// redacts values for keys matching common credential patterns. This is defense
// in depth — credential-carrying types also implement slog.LogValuer to exclude
// secrets, but ReplaceAttr catches anything that slips through.
// See docs/secure-logging-rules.md Rule 3.
//
// The level parameter controls the minimum level emitted. main() calls this
// three times: once (at ERROR) for the standalone --health probe path, once at
// INFO to bootstrap logging before LoadConfig runs (so config loading itself
// can emit logs), then again with the user-configured level from cfg.LogLevel
// after validation.
//
// identityAttrs are the resource-derived default attributes (SOL-152425, Story
// 34: service.name and, when configured, deployment.environment.name and
// cloud.region — see internal/observability/resource.SlogAttrs) bound onto
// every line this handler emits. nil for the first two call sites, which run
// before cfg (and so the identity resource) exists; non-nil for the
// post-LoadConfig call, which is the only one with an identity to attach.
func newSlogHandler(level slog.Level, identityAttrs []slog.Attr) slog.Handler {
	jsonHandler := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level:       level,
		ReplaceAttr: redactSecretAttr,
	})

	// Bind the identity attributes at the root, below (before) the
	// correlation wrapper: they are static for the process's lifetime, so
	// slog's own WithAttrs is sufficient — no per-record decorator logic like
	// correlation_id's needs, since these values never vary by request.
	// ReplaceAttr above still runs over every attribute a derived handler
	// emits, these included.
	var base slog.Handler = jsonHandler
	if len(identityAttrs) > 0 {
		base = jsonHandler.WithAttrs(identityAttrs)
	}

	// Wrap so every request-scoped log line carries a correlation_id
	// attribute (SOL-151280). The wrapper is installed unconditionally;
	// gating is transitive: correlation.From(ctx) returns "" when the
	// correlation middleware is not wired (OBS_CORRELATION_ID_ENABLED off) or
	// for startup/non-request logs, so no correlation_id is emitted and
	// output matches today exactly. This also covers the pre-config
	// bootstrap handler, which is built before cfg is available and so
	// cannot consult Enabled(cfg). Redaction is preserved: the wrapper
	// delegates Handle to base, which still owns and runs the ReplaceAttr
	// filter above.
	return correlation.NewSlogHandler(base)
}

// buildMux creates the HTTP route multiplexer with basic routes.
// The /mcp route is registered separately in main() with auth middleware.
// Both main() and tests use this function to avoid route drift.
//
// readiness backs the /readyz endpoint (and its /ready alias), which reflects
// the MCP server's OWN readiness and is decoupled from the broker — it makes no
// broker calls.
func buildMux(readiness *health.ReadinessState) *http.ServeMux {
	mux := http.NewServeMux()

	// Liveness probe. /livez is the canonical liveness endpoint and returns
	// {"status":"alive"}. /health is retained for backward compatibility and
	// preserves its original {"status":"healthy"} body — it is a SEPARATE handler
	// instance, NOT a body-identical alias, so external consumers that parse
	// .status == "healthy" keep working. Both probes are unconditional (200 on
	// GET, 405 otherwise) and never flag-gated.
	mux.Handle("/livez", health.LivezHandler())
	mux.Handle("/health", health.HealthHandler())

	// Readiness probe. /readyz reflects the MCP server's OWN readiness only
	// (initialized, not draining, required listeners bound) and is decoupled
	// from broker reachability (ADR-004 / ISSUE-026) — it makes no broker calls.
	// Like /livez it is unconditional (no flag).
	readyz := health.ReadyzHandler(readiness)
	mux.Handle("/readyz", readyz)

	// /ready is a body-identical alias of /readyz (SOL-151285 / Story 11). It
	// shares the SAME handler instance, so GET /ready and GET /readyz return
	// identical status and body. The legacy broker-dialing /ready handler was
	// removed: readiness is the MCP server's own state, not broker reachability.
	mux.Handle("/ready", readyz)

	return mux
}

// registerMetadataRoutes installs the configured RFC 9728 PRM paths.
func registerMetadataRoutes(mux *http.ServeMux, cfg *config.ServerConfig) {
	prm := auth.NewAdvertisedPRM(auth.AdvertisedPRMInput{
		Mode:            cfg.MCPClientAuth.Mode,
		ResourceURL:     cfg.MCPClientAuth.ResourceURL,
		Issuer:          cfg.MCPClientAuth.Issuer,
		ScopesSupported: cfg.MCPClientAuth.ScopesSupported,
	})
	paths := prm.Paths()
	for _, path := range paths {
		mux.Handle(path, prm.Handler())
	}
	if len(paths) > 0 {
		prm.Log()
	}
}

// buildRootHandler returns the outermost HTTP handler for the server: the mux
// always wrapped with panic-recovery as the OUTERMOST layer (ADR-001 chain
// ordering). Recovery is unconditional — a safety net with no production reason
// to disable.
//
// Recovery wraps the WHOLE mux, so it covers every route — the standalone
// /livez, /health, /ready, /readyz probes (and the future /metrics), the
// catch-all 404, and the authenticated /mcp chain — sitting OUTSIDE the per-route
// correlation.Middleware that main() installs only on /mcp. The two are
// different layers and never conflict: recovery wraps the mux; correlation
// wraps a handler inside it.
//
// Extracted from main() so the composition test can assert the assembled chain
// order against the real wiring rather than a hand-rebuilt copy.
func buildRootHandler(mux *http.ServeMux) http.Handler {
	return recovery.HTTPMiddleware(mux)
}

// healthConfig holds the minimal server settings needed by the --health probe.
type healthConfig struct {
	Port     int
	Scheme   string // "http" or "https"
	CertFile string // tls_cert_file, pinned by the probe when Scheme is https
}

// healthProbeTimeout bounds the whole --health request. It sits deliberately
// inside the Dockerfile HEALTHCHECK's own 3s timeout rather than matching it: the
// two deadlines race, and only one of the outcomes is diagnosable. When the probe
// times out first it writes the reason to stderr and Docker records it in
// State.Health.Log; when Docker kills the probe the exit is silent. A hung server
// is exactly when the operator needs that line, so the probe must lose the race
// by design. TestHealthProbeTimeout_IsUnderDockerHealthcheckTimeout parses the
// Dockerfile and fails if the margin disappears.
const healthProbeTimeout = 2500 * time.Millisecond

// healthProbeTLSConfig builds the TLS client config for the --health probe when
// the server is serving HTTPS.
//
// The probe talks to the server over loopback, where the server's certificate
// usually does not carry a "localhost" SAN — historically the reason this code
// disabled verification outright. Instead of that, pin the certificate the
// server is configured to present: put it in the trust pool and verify against
// the SAN it actually carries. Go accepts a chain whose leaf is itself in the
// root pool, so this holds whether the configured certificate is self-signed or
// issued by a private CA.
//
// Returns an error rather than degrading to unverified TLS. The server reads
// this same file to serve TLS, so a certificate the probe cannot read or parse
// is one the server could not have started with — failing the probe reports a
// container that is genuinely unhealthy, not a false alarm.
func healthProbeTLSConfig(certPath string) (*tls.Config, error) {
	pemData, err := os.ReadFile(certPath) //nolint:gosec // path from the trusted config file, same file the server serves TLS from
	if err != nil {
		return nil, fmt.Errorf("read health probe certificate: %w", err)
	}

	// Pin the leaf alone. AppendCertsFromPEM would anchor every certificate in the
	// file, so a leaf+CA bundle (the shape cert-manager and corporate PKI emit)
	// would widen the probe from "this certificate" to "anything that CA ever
	// issued" — including an impostor with the same SAN. Go's verifier
	// short-circuits when the presented leaf is itself in the root pool, so a
	// leaf-only pool verifies both self-signed and CA-issued certificates.
	leaf, err := firstCertificateFromPEM(pemData)
	if err != nil {
		return nil, fmt.Errorf("health probe certificate %s: %w", certPath, err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	serverName := certificateServerName(leaf)
	if serverName == "" {
		// Go's verifier ignores the Common Name, so a certificate with no SAN
		// cannot be verified against any hostname. Say so instead of pretending.
		return nil, fmt.Errorf("health probe certificate %s has no DNS or IP SAN to verify against", certPath)
	}

	return &tls.Config{
		RootCAs:    pool,
		ServerName: serverName,
		MinVersion: tls.VersionTLS12,
	}, nil
}

// firstCertificateFromPEM returns the first CERTIFICATE block in a PEM bundle
// that may also contain intermediates or a private key. That block is the leaf:
// crypto/tls.X509KeyPair matches the private key against Certificate[0], so a
// bundle whose first certificate is not the leaf cannot serve TLS at all.
func firstCertificateFromPEM(pemData []byte) (*x509.Certificate, error) {
	for block, rest := pem.Decode(pemData); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			continue
		}
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parsing certificate: %w", err)
		}
		return leaf, nil
	}
	return nil, errors.New("contains no PEM CERTIFICATE block")
}

// certificateServerName picks the hostname the probe verifies against: a DNS SAN
// if the certificate has one, else an IP SAN. Empty means neither is present.
func certificateServerName(leaf *x509.Certificate) string {
	if len(leaf.DNSNames) > 0 {
		return leaf.DNSNames[0]
	}
	if len(leaf.IPAddresses) > 0 {
		return leaf.IPAddresses[0].String()
	}
	return ""
}

// probeHealth performs the --health request and returns nil when the server
// answers 200. A nil tlsCfg probes over plaintext. Only the status code is
// consulted; the body is discarded.
func probeHealth(healthURL string, tlsCfg *tls.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), healthProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil) //nolint:gosec // loopback health check built from an integer port; no SSRF risk
	if err != nil {
		return fmt.Errorf("building health request: %w", err)
	}

	client := &http.Client{}
	if tlsCfg != nil {
		client.Transport = &http.Transport{TLSClientConfig: tlsCfg}
	}

	resp, err := client.Do(req) //nolint:gosec // taint propagated from healthURL above
	if err != nil {
		return fmt.Errorf("health request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint returned HTTP %d, want 200", resp.StatusCode)
	}
	return nil
}

// healthExitCode runs the whole --health probe for hc and returns the process
// exit code: 0 healthy, 1 otherwise. The reason for a non-zero code is written to
// errOut, which Docker captures into State.Health.Log — the operator's only
// diagnostic channel here, since the probe has no logger. Without it "server
// down", "server returned 503", "certificate unreadable" and "certificate
// verification failed" are indistinguishable, and that last one is the outcome
// that would indicate an actual loopback impersonator.
func healthExitCode(hc healthConfig, healthURL string, errOut io.Writer) int {
	var tlsCfg *tls.Config
	if hc.Scheme == "https" {
		var err error
		if tlsCfg, err = healthProbeTLSConfig(hc.CertFile); err != nil {
			// Unhealthy, not a probe defect: the server serves TLS from this same
			// certificate file. See healthProbeTLSConfig.
			fmt.Fprintln(errOut, err)
			return 1
		}
	}

	if err := probeHealth(healthURL, tlsCfg); err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	return 0
}

// healthConfigFromFile reads port and TLS fields from the config file without
// full validation. Used by --health so the probe targets the same port and
// scheme as the server. Returns defaults (port 0, scheme "http") if no config
// is found or fields are absent.
func healthConfigFromFile() healthConfig {
	var path string
	if v := os.Getenv("CONFIG_FILE"); v != "" {
		path = v
	} else if _, err := os.Stat(defaults.DefaultConfigPathSystem); err == nil {
		path = defaults.DefaultConfigPathSystem
	} else if _, err := os.Stat(defaults.DefaultConfigPathLocal); err == nil {
		path = defaults.DefaultConfigPathLocal
	}
	if path == "" {
		return healthConfig{Scheme: "http"}
	}
	// Resolve through the config package rather than reading the file directly, so
	// .env loading and ${VAR_NAME} substitution match what the server saw. A probe
	// that read `tls_cert_file: "${TLS_CERT_PATH}"` literally would fail to open a
	// certificate the server is serving from perfectly well.
	data, _, err := config.ReadResolvedConfigFile(path)
	if err != nil {
		return healthConfig{Scheme: "http"}
	}
	var cfg struct {
		Port        int    `yaml:"port"`
		TLSCertFile string `yaml:"tls_cert_file"`
		TLSKeyFile  string `yaml:"tls_key_file"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return healthConfig{Scheme: "http"}
	}
	// Trim as LoadConfig does (config.go), so the probe and the server agree on
	// both the paths themselves and on whether TLS is configured at all.
	certFile := strings.TrimSpace(cfg.TLSCertFile)
	keyFile := strings.TrimSpace(cfg.TLSKeyFile)
	scheme := "http"
	if certFile != "" && keyFile != "" {
		scheme = "https"
	}
	return healthConfig{Port: cfg.Port, Scheme: scheme, CertFile: certFile}
}

// newHTTPServer builds the MCP server's *http.Server with the production
// timeout posture from internal/defaults. Extracted so timeout fields can be
// asserted in a unit test without spinning up a real listener. See the
// constants in internal/defaults for the rationale on each timeout value;
// WriteTimeout is deliberately zero to preserve long-lived MCP streamable
// HTTP / SSE responses.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: time.Duration(defaults.DefaultReadHeaderTimeoutSeconds) * time.Second,
		ReadTimeout:       time.Duration(defaults.DefaultReadTimeoutSeconds) * time.Second,
		IdleTimeout:       time.Duration(defaults.DefaultIdleTimeoutSeconds) * time.Second,
	}
}

// limitRequestBody bounds the inbound request body at maxBytes before the
// MCP SDK buffers it with io.ReadAll. A request that declares an oversized
// Content-Length is rejected with 413 before the SDK runs. Bodies without a
// declared length (or that lie) are caught by http.MaxBytesReader, which
// fails the downstream read once the limit is exceeded and closes the
// connection, so an oversized body is never fully buffered; the SDK surfaces
// that read failure to the client as 413 "request body exceeds N bytes".
func limitRequestBody(next http.Handler, maxBytes int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		next.ServeHTTP(w, r)
	})
}

// logConfigLoaded emits the one startup line that confirms which settings took
// effect. It is a function, not inline in main(), so a test can read the line.
func logConfigLoaded(cfg *config.ServerConfig) {
	slog.Info("config loaded",
		slog.Int("broker_count", len(cfg.BrokerAliases())),
		slog.Int("port", cfg.Port),
		slog.String("log_level", cfg.LogLevel),
		slog.Bool("fair_scheduling", *cfg.SEMP.FairScheduling),
		slog.Bool("transport_stateless", cfg.TransportStateless))
}

// newMCPStreamableOptions builds the options for the SDK's streamable-HTTP
// handler. Passing nil here would leave every field at its zero value, which
// for SessionTimeout means "never close an idle session" — see
// defaults.DefaultMCPSessionIdleTimeout for why that leaks and why the value
// is what it is.
//
// stateless is MCP_TRANSPORT_STATELESS. It defaults to false because the
// stateful transport is the only mode we have exercised against real clients.
// SDK v1.8.0 serves protocol 2026-07-28 only when it is true. SessionTimeout
// stays set: it does nothing in stateless mode and is still needed otherwise.
// PropagateRequestCancellation cancels a tool handler when its client drops the
// request. The SDK applies it only to 2026-07-28 requests, which only the
// stateless transport serves, so it follows the setting: it is on in stateless
// mode and off otherwise. Tying it to the setting keeps a later SDK that reads
// it in stateful mode from changing the default.
//
// Deliberately NOT set here: CrossOriginProtection (deprecated; we wrap
// instead — see crossOriginProtection) and MaxRequestBodyBytes (we bound the
// body ourselves in limitRequestBody, ahead of the SDK).
func newMCPStreamableOptions(stateless bool) *mcp.StreamableHTTPOptions {
	return &mcp.StreamableHTTPOptions{
		Stateless:                    stateless,
		SessionTimeout:               defaults.DefaultMCPSessionIdleTimeout,
		PropagateRequestCancellation: stateless,
	}
}

// maxLoggedHeaderBytes bounds a client-supplied header value before it reaches
// the log stream. The cross-origin deny path runs BEFORE auth, so an
// unauthenticated caller controls these values; without a cap each rejected
// request could write up to the server's whole header allowance into the logs.
const maxLoggedHeaderBytes = 256

// truncateForLog bounds an untrusted header value for logging, marking any value
// it shortened so a reader can tell a truncated origin from a genuinely short
// one. slog's own escaping handles control characters in the value; this guards
// volume, not injection.
func truncateForLog(value string) string {
	if len(value) <= maxLoggedHeaderBytes {
		return value
	}
	return value[:maxLoggedHeaderBytes] + "…(truncated)"
}

// crossOriginProtection wraps next with the stdlib's CSRF protection, rejecting
// non-safe cross-origin browser requests with 403.
//
// We wrap rather than set mcp.StreamableHTTPOptions.CrossOriginProtection: that
// field is deprecated in go-sdk v1.6.0 and removed in v1.8.0, and wrapping is
// the SDK's own documented replacement. Until v1.5.0 the SDK applied this check
// by default when opts was nil; v1.6.0 made that conditional on a MCPGODEBUG
// env flag, so an explicit wrap is now the only way to hold the posture.
//
// What Check() allows, and why non-browser clients are unaffected: GET, HEAD,
// and OPTIONS are safe methods and always pass — so the SSE stream is never
// rejected on origin grounds. A request carrying NEITHER Sec-Fetch-Site nor
// Origin is treated as non-browser traffic and passes, which covers every
// client we ship against (Claude Code, SAM's Python agent backend, the Go SDK
// e2e client). Only a browser-initiated cross-origin POST or DELETE is
// rejected. No trusted-origin configuration is needed, because no browser-based
// MCP client exists; http.CrossOriginProtection.AddTrustedOrigin is the
// extension point if one ever does.
//
// Rejections log at WARN with the offending Origin and the correlation ID. The
// Origin is a client-supplied hostname, not a secret, and is safe to log; the
// request body and Authorization header are deliberately never touched here.
func crossOriginProtection(next http.Handler) http.Handler {
	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// host is logged alongside origin because Check rejects by comparing
		// url.Parse(origin).Host against r.Host. Without both values a reader
		// sees the 403 but cannot tell which comparison failed — and when a
		// proxy or ingress rewrites Host, that is the whole diagnosis.
		slog.WarnContext(r.Context(), "cross-origin request rejected",
			slog.String("method", r.Method),
			slog.String("origin", truncateForLog(r.Header.Get("Origin"))),
			slog.String("sec_fetch_site", truncateForLog(r.Header.Get("Sec-Fetch-Site"))),
			slog.String("host", truncateForLog(r.Host)))
		http.Error(w, "cross-origin request denied", http.StatusForbidden)
	}))
	return protection.Handler(next)
}

// mcpRoutePath is a constant because two things must agree on it: mux.Handle
// below, and the tracing entry span's name (`POST /mcp`), which
// buildMCPEndpoint derives from it.
const mcpRoutePath = "/mcp"

// buildMCPEndpoint assembles the /mcp handler chain around authedHandler.
//
// The layer order, outermost first, is: limitRequestBody → correlation →
// tracing → crossOriginProtection → authedHandler. limitRequestBody's Content-Length
// short-circuit rejects an oversized request with 413 BEFORE correlation runs,
// so that 413 carries no correlation ID. This is intentional: correlation sits
// OUTSIDE auth (ADR-001) so a 401 still gets an ID, but the body-limit
// short-circuit sits outside correlation by design. (A streamed oversize body
// instead trips inside the SDK, which returns its own 413 after correlation has
// stamped the ID.)
//
// crossOriginProtection sits INSIDE correlation for the same ADR-001 reason a
// 401 does: an origin rejection is a 403 that an operator needs to correlate
// with the surrounding log lines. It sits OUTSIDE auth so a cross-origin
// request is rejected before the server spends JWT and JWKS validation work on
// it, and so the rejection is reported as the 403 it is rather than being
// masked as a 401 whenever client auth is enabled.
//
// The tracing layer (SOL-152421) sits INSIDE correlation, because the entry
// span stamps the correlation ID and so needs it to exist already, and OUTSIDE
// cross-origin protection, so a 403 origin rejection lands in the trace rather
// than a blind spot.
//
// When correlationEnabled is false the correlation layer is omitted entirely
// (correlation.From then returns ""), and likewise for tracingEnabled — with
// tracing off the assembled chain is byte-identical to what it was before that
// story. Cross-origin protection is unconditional: there is no scenario in
// which disabling it is the right call, so it takes no config flag.
//
// The active-requests gauge sits outermost so it counts every /mcp request,
// including ones rejected below (413/403/401). No-op when tm is nil.
func buildMCPEndpoint(authedHandler http.Handler, correlationEnabled, tracingEnabled bool, tm *metrics.ToolMetrics) http.Handler {
	endpoint := crossOriginProtection(authedHandler)
	if tracingEnabled {
		endpoint = tracing.HTTPMiddleware(mcpRoutePath, endpoint)
	}
	if correlationEnabled {
		endpoint = correlation.Middleware(endpoint)
	}
	endpoint = limitRequestBody(endpoint, defaults.MaxMCPRequestBytes)
	return tools.ActiveRequestsMiddleware(tm, endpoint)
}

// startServer starts httpServer in a background goroutine and returns a channel
// that receives any startup/runtime error (excluding http.ErrServerClosed, which
// is the normal result of Shutdown). The channel is buffered so the goroutine
// never blocks if the receiver is gone.
//
// This replaces the previous pattern of calling os.Exit(1) inside the goroutine,
// which bypassed all deferred cleanup and the graceful-shutdown path.
func startServer(srv *http.Server, tlsCertFile, tlsKeyFile string) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		var listenErr error
		if tlsCertFile != "" && tlsKeyFile != "" {
			slog.Info("server listening with TLS",
				slog.String("addr", srv.Addr),
				slog.String("cert", tlsCertFile))
			listenErr = srv.ListenAndServeTLS(tlsCertFile, tlsKeyFile)
		} else {
			slog.Info("server listening",
				slog.String("addr", srv.Addr))
			listenErr = srv.ListenAndServe()
		}
		if listenErr != nil && !errors.Is(listenErr, http.ErrServerClosed) {
			slog.Error("server failed", slog.String("error", listenErr.Error()))
			errCh <- listenErr
		}
	}()
	return errCh
}

// wireMetricsEndpoint decides what the metrics egress leaves on /readyz. A
// provider build failure is registered as the "metrics_provider" probe — named
// for what failed, since in OTLP-only mode no endpoint was ever going to bind;
// "metrics_endpoint" (serveMetricsEndpoint) stays the name for a listener that
// could not bind — so it shows on the first check whichever egress was asked
// for. A built provider gets its scrape listener only when
// OBS_METRICS_SCRAPE_ENABLED is on. An
// OTLP-only deployment (SOL-154607) binds nothing — the OTLP reader inside
// the provider pushes on its own goroutine — so it leaves readiness untouched
// here and metrics_bind_address is never opened. Split out of main() so a
// wiring test can pin that without starting the rest of startup.
func wireMetricsEndpoint(cfg *config.ServerConfig, readiness *health.ReadinessState, provider *metrics.Provider, buildErr error) {
	if buildErr != nil {
		readiness.RegisterListener("metrics_provider", func() error { return buildErr })
		return
	}
	if provider != nil && cfg.Observability.MetricsScrapeEnabled {
		serveMetricsEndpoint(cfg, readiness, provider)
	}
}

// startMetricsEndpoint serves Prometheus /metrics on its own listener and
// registers a "metrics_endpoint" readiness probe. Returns the provider for
// instrument registration, or nil if the provider failed to build or the
// listener failed to bind (both surface on /readyz).
//
// res is the shared identity resource (SOL-152425, Story 34); see
// resource.New's caller in main() for where it's built.
//
// The caller registers the returned provider's Shutdown as a shutdown hook, so
// the meter provider is flushed on graceful shutdown.
func serveMetricsEndpoint(cfg *config.ServerConfig, readiness *health.ReadinessState, provider *metrics.Provider) {
	mux := http.NewServeMux()
	mux.Handle("/metrics", provider.Handler())
	srv := newHTTPServer(cfg.Observability.MetricsBindAddress, mux)

	// Open the port and wait, so a failure (e.g. port in use) shows on /readyz.
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", srv.Addr)
	if err != nil {
		slog.Error("metrics endpoint failed to bind",
			slog.String("addr", srv.Addr), slog.String("error", err.Error()))
		readiness.RegisterListener("metrics_endpoint", func() error { return err })
		return
	}

	// Holds the listener's current state: empty while it serves, or the error if
	// it dies later. The probe reads this, so a later failure shows on /readyz.
	var serveErr atomic.Pointer[error]
	readiness.RegisterListener("metrics_endpoint", func() error {
		if e := serveErr.Load(); e != nil {
			return *e
		}
		return nil
	})

	go func() {
		slog.Info("metrics endpoint listening", slog.String("addr", srv.Addr))
		if e := srv.Serve(ln); e != nil && !errors.Is(e, http.ErrServerClosed) {
			slog.Error("metrics endpoint failed", slog.String("error", e.Error()))
			serveErr.Store(&e)
		}
	}()
}

// drainAndShutdown performs the SIGTERM graceful-drain sequence (SOL-151288).
// In strict order it:
//
//  1. SetShuttingDown FIRST, so /readyz flips to 503 ("shutting_down")
//     immediately — within AC #5's 1s budget, before any sleep — and the
//     orchestrator stops routing new traffic to this pod.
//  2. sleeps drainDelay (the propagation window) so K8s observes the not-ready
//     state and deregisters the pod from its endpoint set. The distroless image
//     has no shell, so there is no preStop hook; this delay runs IN-PROCESS.
//  3. gracefully shuts the HTTP server down so in-flight requests drain.
//
// Step 1 happens before the sleep so readiness flips with no dependence on the
// drain delay (verified by the zero-delay test). drainDelay <= 0 skips the
// sleep but still flips readiness and shuts down. This is the signal-path only;
// the startup-error path calls gracefulShutdown directly and does NOT drain
// (a process that never began serving has nothing to drain and no reason to
// advertise a propagation window).
//
// The shutdownTimeout budget is passed through to gracefulShutdown, which
// builds its own timeout context AFTER this function's drain sleep returns. The
// drain delay therefore does NOT eat into the shutdown budget: Shutdown gets
// the full shutdownTimeout to drain in-flight requests, exactly as the K8s
// terminationGracePeriodSeconds calculation in deploy/kubernetes/deployment.yaml
// assumes (grace = drainDelay + shutdownTimeout + buffer).
//
// forceSig carries a SECOND shutdown signal (SOL-151437). A second SIGINT/SIGTERM
// arriving while the drain window is sleeping short-circuits the rest of the
// sequence: forceClose drops in-flight connections and we return immediately,
// skipping the graceful wait. Readiness has already flipped to 503 above, so a
// forced exit still leaves /readyz correct. A nil forceSig (the startup-error
// path, which never drains) simply never fires that select case.
func drainAndShutdown(srv shutdowner, readiness *health.ReadinessState, drainDelay, shutdownTimeout time.Duration, forceSig <-chan os.Signal, shutdownHooks *hooks.Registry) error {
	readiness.SetShuttingDown()
	slog.Info("draining before shutdown",
		slog.String("reason", "signal"),
		slog.Duration("drain_delay", drainDelay))
	if drainDelay > 0 {
		timer := time.NewTimer(drainDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
			// Drain window elapsed normally; fall through to the graceful wait.
		case sig := <-forceSig:
			forceClose(srv, sig)
			return nil
		}
	}
	return gracefulShutdown(srv, shutdownTimeout, forceSig, shutdownHooks)
}

// forceClose is the shared "second signal" reaction (SOL-151437): a single WARN
// line naming the triggering signal, then srv.Close() to drop in-flight
// connections immediately. Close is the only way to actually drop connections —
// cancelling Shutdown's context would merely stop the wait and leave them open.
// http.Server.Close is safe to call even if Shutdown is concurrently running or
// has already returned, so this never double-closes.
func forceClose(srv shutdowner, sig os.Signal) {
	slog.Warn("second signal received, forcing immediate shutdown; in-flight connections dropped without draining",
		slog.String("signal", sig.String()))
	if err := srv.Close(); err != nil {
		slog.Error("forced close failed", slog.String("error", err.Error()))
	}
}

// drainDelayForSignal returns the drain delay to apply for the received
// shutdown signal. SIGTERM (orchestrator-initiated, e.g. Kubernetes) gets the
// configured drain window so the orchestrator can deregister the pod before we
// stop accepting. SIGINT (os.Interrupt, a local Ctrl-C) skips the drain
// entirely — there is no orchestrator to wait for — so it returns 0.
func drainDelayForSignal(sig os.Signal, configured time.Duration) time.Duration {
	if sig == os.Interrupt { // syscall.SIGINT
		return 0
	}
	return configured
}

// shutdowner is the subset of *http.Server that gracefulShutdown drives. It
// exists so a test can substitute a fake that captures the deadline of the
// context handed to Shutdown — proving the full timeout budget is granted at
// the moment Shutdown is called, after the drain sleep
// (TestDrainAndShutdown_ShutdownGetsFullBudgetAfterDrain). *http.Server
// satisfies it; production always passes the real server.
type shutdowner interface {
	Shutdown(ctx context.Context) error
	Close() error
}

// gracefulShutdown shuts srv down within a fresh timeout-bounded context,
// falling back to a forced Close if the graceful shutdown times out (so the
// process is never wedged by a connection that refuses to drain). It returns
// the Shutdown error for the caller's exit-status decision; the forced-close
// fallback is handled internally. This is the shared shutdown step for both the
// signal path (via drainAndShutdown) and the startup-error path (called
// directly, no drain).
//
// gracefulShutdown OWNS the timeout context: it creates it here, immediately
// before srv.Shutdown, so the deadline always covers the FULL timeout from the
// moment Shutdown begins. On the signal path this happens AFTER drainAndShutdown
// has already slept the drain delay, so the drain delay never consumes any of
// the shutdown budget.
//
// forceSig carries a SECOND shutdown signal (SOL-151437). Shutdown runs in a
// goroutine so we can select between it completing and a second signal arriving:
// on a second signal forceClose drops in-flight connections (which also unblocks
// the in-flight Shutdown) and we return immediately. The result channel is
// buffered so that goroutine can always send and exit even after we have
// returned via the force path — no goroutine leak. A nil forceSig (the
// startup-error path) never fires that case, so that path keeps its exact
// prior behavior, including the Shutdown-timed-out forced-close fallback.
//
// shutdownHooks runs (SOL-152449) once srv.Shutdown has settled, success or
// timed-out-then-forced-close alike — never while requests may still be
// in-flight. A second signal before that point skips hooks entirely; one
// during the flush (runShutdownHooks) cuts it short instead. Either way,
// "stop now" outranks a telemetry flush.
func gracefulShutdown(srv shutdowner, timeout time.Duration, forceSig <-chan os.Signal, shutdownHooks *hooks.Registry) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- srv.Shutdown(ctx) }()

	select {
	case err := <-shutdownDone:
		if err != nil {
			slog.Error("shutdown timed out, forcing close", slog.String("error", err.Error()))
			if closeErr := srv.Close(); closeErr != nil {
				slog.Error("forced close failed", slog.String("error", closeErr.Error()))
			}
		}
		runShutdownHooks(shutdownHooks, forceSig)
		return err
	case sig := <-forceSig:
		forceClose(srv, sig)
		return nil
	}
}

// runShutdownHooks flushes shutdownHooks within DefaultShutdownHookTimeoutSeconds.
// A second signal (SOL-151437) mid-flush cancels it immediately instead of
// waiting out the budget — the same "stop now" guarantee as the rest of
// shutdown.
func runShutdownHooks(shutdownHooks *hooks.Registry, forceSig <-chan os.Signal) {
	hookCtx, hookCancel := context.WithTimeout(context.Background(), time.Duration(defaults.DefaultShutdownHookTimeoutSeconds)*time.Second)
	defer hookCancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		shutdownHooks.RunAll(hookCtx)
	}()

	select {
	case <-done:
	case sig := <-forceSig:
		slog.Warn("second signal received during shutdown-hook flush; abandoning remaining hooks",
			slog.String("signal", sig.String()))
		hookCancel()
	}
}

const otlpMetricsEndpointUnsetWarning = "OTLP metrics push is enabled but neither OTEL_EXPORTER_OTLP_ENDPOINT nor " +
	"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT is set; the SDK defaults to localhost:4317, " +
	"which pushes into nothing unless a collector is actually listening there"

// warnIfOTLPEndpointUnset logs the effective OTLP endpoint and its source
// (an explicit env var, or the SDK's own default) when the push flag is on.
// With neither OTEL_EXPORTER_OTLP_ENDPOINT nor OTEL_EXPORTER_OTLP_METRICS_ENDPOINT
// set, the SDK defaults to localhost:4317 — legitimate for a co-located
// sidecar collector, but otherwise a silent push into nothing for the life
// of the process, with no error anywhere to surface it. Diagnostic only: the
// actual exporter still resolves these env vars itself (see newOTLPReader's
// doc comment for why this server reads none of them explicitly elsewhere).
func warnIfOTLPEndpointUnset(cfg config.ObservabilityConfig) {
	if !cfg.MetricsOTLPEnabled {
		return
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT") != "" {
		return
	}
	slog.Warn(otlpMetricsEndpointUnsetWarning)
}

// registerShutdownHooks registers the shutdown flush for each provider that
// was actually built, so main() has one call site instead of a Register call
// scattered next to each provider's own construction, and so a wiring test
// can exercise the registration logic directly (SOL-153965) without running
// the rest of main()'s startup — network binds, OTLP exporter construction,
// route wiring — the way resource_wiring_test.go's own doc comment names as
// exactly the thing it could not do before this seam existed.
//
// A nil provider is silently skipped: metricsProvider is nil with both
// metrics egress flags off (or on build failure), and tracerProvider is nil
// with OBS_TRACING_ENABLED off. Registration order (metrics, then tracer)
// matches the order the two providers are built in main(), which is what
// TestRegisterShutdownHooks_BothProvidersRegistered pins.
func registerShutdownHooks(reg *hooks.Registry, metricsProvider *metrics.Provider, tracerProvider *tracing.Provider) {
	if metricsProvider != nil {
		reg.Register("metrics_provider", metricsProvider.Shutdown)
	}
	if tracerProvider != nil {
		reg.Register("tracer_provider", tracerProvider.Shutdown)
	}
}

// registerSEMPv1Tools attaches every Go-native SEMPv1 tool handler to mgr.
// New SEMPv1 tools should be added here as they land — this is the single
// source of truth for which v1 tools the server exposes. The handlers flow
// through the same RegisterWithServer pass as composite tools, so they
// inherit input-schema validation, broker resolution, and structured
// logging without further plumbing.
func registerSEMPv1Tools(mgr *tools.ToolManager) {
	mgr.Register(redundancy.NewHandler())
	mgr.Register(brokerstatus.NewHandler())
	mgr.Register(discardstats.NewHandler())
}

// registerMixedTools attaches native Go tool handlers that use BOTH the SEMPv2
// and SEMPv1 clients in one call. get-queue-metrics merges the SEMPv2 monitor
// snapshot with the authoritative SEMPv1 live-depth block; it is read-only and
// registers regardless of enable_write_tools.
func registerMixedTools(mgr *tools.ToolManager) {
	mgr.Register(queuemetrics.NewHandler())
}

// newTokenExchanger builds the process-wide Exchanger and the IdP HTTP
// client it uses. It does no gating of its own — the caller decides
// whether to invoke it.
//
// PRECONDITION: the caller has already verified that the Hop-2 OAuth
// runtime should run in this process, i.e. ServerConfig.Hop2OAuthActive()
// returned true and oauthCfg is the (non-nil) global broker_oauth block.
// Calling this function when the runtime is not active will construct
// resources for a path that has no consumer, which is exactly what the
// top-level gate in main() is there to prevent.
//
// Constructing this exchanger allocates: an *http.Client for the IdP,
// a *tokenexchange.Exchanger holding the client secret in memory, and
// a singleflight.Group for request deduplication. None of these make an
// outbound network call at construction time; the first IdP request
// happens when a request-path goroutine calls Exchanger.Exchange().
// (idpclient.NewRetryingHTTPClient wraps NewHTTPClient, which does read
// local trust-store material — SSL_CERT_FILE and the system cert pool —
// so this is filesystem/OS I/O, but not network.)
//
// The client is the retrying variant: token-exchange calls transparently
// retry 5xx and connection errors (see internal/idpclient/retrying.go).
// JWKS refresh and OIDC discovery keep the non-retrying NewHTTPClient —
// they are read-only lookups where a single failure is the right signal.
func newTokenExchanger(oauthCfg *config.BrokerOAuthConfig) (*tokenexchange.Exchanger, error) {
	// Retry knobs sourced from the tokenexchange package so per-attempt
	// timeout, retry count, backoff bounds, and the derived chain deadline
	// stay coherent. The per-attempt Timeout is applied via WithTimeout to
	// the inner *http.Client that NewRetryingHTTPClient composes.
	httpClient, err := idpclient.NewRetryingHTTPClient(
		idpclient.RetryOptions{
			MaxRetries:   tokenexchange.DefaultMaxRetries,
			RetryWaitMin: tokenexchange.DefaultRetryWaitMin,
			RetryWaitMax: tokenexchange.DefaultRetryWaitMax,
		},
		idpclient.WithTimeout(tokenexchange.DefaultPerAttemptTimeout),
	)
	if err != nil {
		return nil, fmt.Errorf("creating IdP HTTP client: %w", err)
	}
	// No clock skew is passed: DefaultTokenExpirySkew is already deducted from
	// every token's ExpiresAt when the IdP response is parsed, and the cache
	// treats ExpiresAt as the true expiry (see cache.CachedCredential).
	tokenCache, err := cache.NewTokenCache(cache.CacheConfig{
		MaxSize: defaults.DefaultOAuthCacheMaxSize,
		MaxTTL:  defaults.DefaultMaxOAuthTokenTTL,
	})
	if err != nil {
		return nil, fmt.Errorf("creating token cache: %w", err)
	}
	exchanger, err := tokenexchange.FromConfig(oauthCfg, httpClient, tokenCache)
	if err != nil {
		// Cache already started its Otter eviction goroutine on construction.
		// Release it before returning so the failed-startup path doesn't leak
		// resources (the eventual os.Exit(1) reaps them anyway, but a test
		// that drives this path would leak per invocation).
		if closeErr := tokenCache.Close(); closeErr != nil {
			slog.Warn("closing token cache after exchanger construction failed",
				slog.String("error", closeErr.Error()))
		}
		return nil, fmt.Errorf("creating token exchanger: %w", err)
	}
	logAttrs := []any{
		slog.Bool("expiry_fallback_configured", oauthCfg.TokenExpiryFallback != nil),
	}
	if oauthCfg.TokenExpiryFallback != nil {
		logAttrs = append(logAttrs, slog.Duration("expiry_fallback", *oauthCfg.TokenExpiryFallback))
	}
	slog.Info("token exchanger created for broker OAuth", logAttrs...)
	return exchanger, nil
}

// buildToolPolicy is the single, tested decision point for whether the server
// runs with tool authorization and which compiled Policy to use. Extracted so
// the invariant "gate enabled ⟺ returned policy is non-nil" is a
// postcondition of a named function rather than folklore scattered across
// startup.
//
// Returns (nil, nil) when the gate is off, (policy, nil) on success,
// (nil, err) on compilation failure — callers must fail startup on the last.
// Main's fail-closed guard immediately after this call asserts the mirror
// direction so any future refactor that breaks the postcondition aborts
// startup rather than silently bypassing authorization.
func buildToolPolicy(cfg *config.ServerConfig) (*authz.Policy, error) {
	if !config.ToolAuthorizationEnabled(cfg) {
		return nil, nil
	}
	return authz.NewPolicy(*cfg.MCPClientAuth.ToolAuthorization)
}

// installToolListFiltering installs the tools/list filter when a policy exists
// and filter_tools_list is on, and states the posture in every case.
//
// Gating on the policy rather than on ToolAuthorizationEnabled checks the thing
// the filter actually needs, and buildToolPolicy already folded the enabled
// check into it.
//
// Flag on with no policy is a WARN, not a fatal: the state is inert, and it is
// what flipping the master switch during an incident produces.
func installToolListFiltering(server *mcp.Server, cfg *config.ServerConfig, policy *authz.Policy, groupsClaimName string) {
	// Nil block in non-oauth mode reads as off; the helper is nil-safe.
	flagSet := config.FilterToolsListEnabled(cfg.MCPClientAuth.ToolAuthorization)

	if policy == nil {
		if flagSet {
			slog.Warn("tools/list filtering is disabled",
				slog.String("reason", "tool_authorization.enabled is false"))
		} else {
			slog.Info("tools/list filtering is disabled",
				slog.String("reason", "filter_tools_list not set"))
		}
		return
	}

	if !flagSet {
		slog.Info("tools/list filtering is disabled",
			slog.String("reason", "filter_tools_list not set"))
		return
	}

	server.AddReceivingMiddleware(tools.WithListFiltering(policy, groupsClaimName))
	slog.Info("tools/list filtering is enabled")
}

// installRequestMiddleware registers the MCP receiving middleware every request
// passes through, in the order they must run.
//
// The order is load-bearing, and this function is the only place it is
// expressed. AddReceivingMiddleware wraps the current handler, so the LAST
// registration is the outermost and runs FIRST. Reordering these statements
// would silently strip identity from every tools/list audit record, or pin
// every record to the session's first correlation ID, while leaving the rest
// of the suite green — so TestPrincipalReachesListFiltering and
// TestInstallRequestMiddleware_LogsRequestExtraEnabled call THIS function,
// not a copy of its body.
func installRequestMiddleware(server *mcp.Server, cfg *config.ServerConfig, policy *authz.Policy, groupsClaimName string) {
	// Narrow tools/list to what each caller may invoke. Off by default; when
	// off, AddReceivingMiddleware is never called and dispatch is unchanged.
	installToolListFiltering(server, cfg, policy, groupsClaimName)

	// Attach the caller Principal every audit site reads (SOL-152087). After
	// the filter, so it runs first and the filter can read what it attaches.
	// Unconditional: in auth mode "disabled" no request carries a token, so
	// the middleware attaches nothing and audit lines keep their no-identity
	// shape.
	server.AddReceivingMiddleware(auth.PrincipalMiddleware())

	// Copy this POST's Extra.Header onto the JSON-RPC handler ctx so hop 2 and
	// correlation.From see this request, not initialize (SOL-153935). Last, so
	// it is outermost and runs first: everything above logs through the
	// correlation slog handler, which reads the ID off ctx, so the ID must be
	// refreshed before any of them run. Registration is always on — hop 2 and
	// correlation.From have no other per-POST pipe — but the correlation copy
	// inside it is gated on correlationEnabled: with the capability off, the
	// HTTP correlation.Middleware is never wired (see buildMCPEndpoint), so a
	// client-supplied traceparent/X-Correlation-ID must not reach ctx here
	// either, or the capability-off invariant would be false.
	correlationEnabled := correlation.Enabled(cfg.Observability)
	server.AddReceivingMiddleware(auth.RequestExtraMiddleware(correlationEnabled))
	slog.Info("request extra middleware is installed (always on)")
}

// logStartupBanners emits the boot-time WARN banners: auth-mode signal,
// static-cleartext exposure, OAuth plaintext-listener acknowledgement, and the
// metrics-listener-wider-than-MCP exposure.
func logStartupBanners(cfg *config.ServerConfig) {
	banner.LogStartupAuthMode(cfg.MCPClientAuth.Mode, cfg.MCPClientAuth.Issuer, cfg.BindAddress())
	if cfg.StaticTokenExposedCleartext() {
		banner.LogStaticCleartextExposure(cfg.BindAddress())
	}
	if cfg.OAuthPlaintextListenerAcknowledged() {
		banner.LogOAuthPlaintextListener(cfg.BindAddress())
	}
	if cfg.MetricsListenerWiderThanMCP() {
		banner.LogMetricsAllInterfacesExposure(cfg.Observability.MetricsBindAddress, cfg.BindAddress())
	}
}

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println(version.Version())
		os.Exit(0)
	}

	if len(os.Args) == 2 && os.Args[1] == "--health" {
		// Install the redacting handler at ERROR before anything on the probe path
		// can log. Two reasons, both from resolving the config through
		// config.ReadResolvedConfigFile, which calls loadEnvFile: that function logs
		// at INFO when it finds a .env file, and this branch runs before the
		// bootstrap SetDefault below, so the line would go out through Go's default
		// text handler — into State.Health.Log on every successful probe, sharing
		// the channel this probe uses for its own failure diagnostics. Raising the
		// level to ERROR silences it, and installing newSlogHandler means anything
		// reachable from here is covered by the ReplaceAttr redaction safety net
		// (secure-logging Rule 3) rather than bypassing it. The probe's own output
		// goes to stderr directly via healthExitCode, unaffected by this level.
		slog.SetDefault(slog.New(newSlogHandler(slog.LevelError, nil)))

		hc := healthConfigFromFile()
		port := defaults.DefaultPort
		if v := os.Getenv("MCP_SERVER_PORT"); v != "" {
			if p, err := strconv.Atoi(v); err == nil {
				port = p
			}
		} else if hc.Port != 0 {
			port = hc.Port
		}
		healthURL := hc.Scheme + "://localhost:" + strconv.Itoa(port) + "/health"
		os.Exit(healthExitCode(hc, healthURL, os.Stderr))
	}

	// 0. Bootstrap slog at INFO so LoadConfig can emit logs. The handler is
	//    swapped with the user-configured level (cfg.LogLevel) after LoadConfig
	//    validates it. UnmarshalText is infallible here because validate() in
	//    the config package already proved cfg.LogLevel is one of the valid
	//    level names.
	slog.SetDefault(slog.New(newSlogHandler(slog.LevelInfo, nil)))

	slog.Info("server starting", slog.String("version", version.Version()))

	// One-line release disclaimer, emitted once on every startup regardless of
	// auth mode. It is deliberately SEPARATE from the insecure-mode banners in
	// internal/banner (those are reserved for security-mode signals and must not
	// be diluted). Emitted here in the bootstrap-INFO window — before the slog
	// handler is reconfigured to cfg.LogLevel — so it stays visible even when the
	// operator sets a higher log level. Wording tracks the README Disclaimer
	// section and is finalized by Legal.
	slog.Info("Community-supported open-source software, provided AS IS with no warranty. " +
		"AI-driven; review output before acting. See the Disclaimer in the README.")

	// 1. Load config. config.Load handles path resolution internally
	//    (CONFIG_FILE env var, then /etc/mcp-server/config.yaml, then
	//    ./broker-config.yaml). See config.Load docs for exact semantics.
	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", slog.String("error", err.Error()))
		os.Exit(1)
	}

	// Shared identity resource (SOL-152425, Story 34): one construction site
	// for the default slog attributes, the metrics meter provider, and the
	// tracer provider (both further down in main), so none of the three can
	// disagree about which instance emitted a log line, a series, or a span.
	// Built immediately after cfg loads and applied to slog right away (still
	// at bootstrap-INFO — see the interim SetDefault below), so it reaches
	// logStartupBanners next, not just the "config loaded" line after it: an
	// insecure-mode banner is exactly the kind of line an aggregator needs
	// attributed to an instance. A build failure is not fatal —
	// sdkresource.Default() alone is a safe (merely less identifying)
	// fallback, and refusing to serve MCP traffic over an identity-attribute
	// problem would be a bad trade.
	//
	// The fallback is unreachable as written: New's only error is Merge's
	// ErrSchemaURLConflict, and it builds both sides from the same
	// base.SchemaURL(), so they cannot differ. It is kept because that is a
	// property of New's internals rather than of its contract. Note what it
	// would cost if a future change made it reachable: sdkresource.Default()
	// is the UNSTRIPPED base, so an empty OTEL_RESOURCE_ATTRIBUTES entry
	// would put cloud.region="" back on target_info (SlogAttrs guards the
	// log-line half independently, for any resource). Give it the stripped
	// base instead of widening it (SOL-154727).
	res, identity, err := resource.New(cfg.Observability, version.Version())
	identityResolved := err == nil
	if err != nil {
		slog.Error("observability identity resource unavailable; falling back to SDK defaults",
			slog.String("error", err.Error()))
		res = sdkresource.Default()
	}
	identityAttrs := resource.SlogAttrs(res)

	// Interim reconfigure: still bootstrap-INFO (cfg.LogLevel isn't applied
	// until below), but now carrying the identity attributes, so
	// logStartupBanners next — and everything after it — has them. Avoids
	// leaving the pre-identity bootstrap handler in place for even one more
	// line.
	slog.SetDefault(slog.New(newSlogHandler(slog.LevelInfo, identityAttrs)))

	// Loud, refactor-robust signal of the configured client auth mode.
	// MUST run before the slog handler gets reconfigured to the user log
	// level — at this point the bootstrap handler is at INFO, so WARN
	// banner entries are always visible regardless of cfg.LogLevel.
	// DO NOT move this into middleware; see internal/banner/banner.go.
	logStartupBanners(cfg)

	// The resolved identity, and which input won each attribute. Nothing
	// else announces this, and each resolves through a chain up to five
	// sources deep (SOL-154727). It matters most for service.instance.id:
	// since SOL-154608 an OTEL_RESOURCE_ATTRIBUTES entry outranks the
	// downward-API pod name, so a platform injecting one shared value across
	// a Deployment collapses every replica onto a single instance id — and
	// service.instance.id is excluded from the per-line identity attributes,
	// so nothing in the log stream would otherwise show it.
	//
	// Placed here for the same reason logStartupBanners is, and it is load
	// bearing for the same reason: emitted after the reconfigure below, this
	// line would vanish at log_level: warn or error, which is precisely when
	// an operator has least other signal. A diagnostic for a silent
	// misconfiguration cannot itself be silenceable.
	//
	// Skipped when New failed: res is then a bare sdkresource.Default() and
	// the zero Identity would report four empty values under no source at
	// all, which is worse than the error already logged above. See
	// resource.Identity.LogAttrs for the key naming.
	if identityResolved {
		slog.LogAttrs(context.Background(), slog.LevelInfo,
			"observability identity resolved", identity.LogAttrs()...)
	}

	// Reconfigure slog with the user-configured level. cfg.LogLevel is
	// validated and normalized to one of debug/info/warn/error. Same
	// identityAttrs as above — only the level changes here.
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.LogLevel))
	slog.SetDefault(slog.New(newSlogHandler(level, identityAttrs)))

	// fair_scheduling is reported for the same reason the observability flags
	// below are: it is documented as a kill switch for a production incident,
	// so an operator who throws it needs to confirm it took effect, and anyone
	// reading logs afterwards needs to know which mode the pod ran in. Safe to
	// dereference — applyDefaults fills it (SOL-153441).
	logConfigLoaded(cfg)

	// One-line summary of which observability capabilities are enabled, so
	// operators can confirm the door-closing defaults and any OBS_* overrides
	// took effect at startup.
	//
	// Two of these are wired: correlation IDs (SOL-151279) and saturation
	// events (SOL-153443, as log lines — see docs/observability.md). Metrics,
	// audit and tracing remain flags with no emission behind them.
	slog.Info("observability config loaded",
		slog.Bool("correlation_id", cfg.Observability.CorrelationIDEnabled),
		slog.Bool("metrics_scrape", cfg.Observability.MetricsScrapeEnabled),
		slog.Bool("metrics_otlp", cfg.Observability.MetricsOTLPEnabled),
		slog.Bool("audit_log", cfg.Observability.AuditLogEnabled),
		slog.Bool("tracing", cfg.Observability.TracingEnabled),
		slog.Bool("saturation_events", cfg.Observability.SaturationEventsEnabled),
		slog.Bool("auth_failure_counter", cfg.Observability.AuthFailureCounterEnabled))

	// 2. Parse embedded OpenAPI specs
	operations, err := sempv2.ParseSpecs(specs.FS)
	if err != nil {
		slog.Error("failed to parse OpenAPI specs", slog.String("error", err.Error()))
		os.Exit(1)
	}
	slog.Info("parsed OpenAPI specs",
		slog.Int("operation_count", len(operations)))

	// 3. Build token exchanger only when the Hop-2 OAuth runtime is fully
	//    active — both preconditions must hold: broker_oauth: is populated
	//    AND at least one broker uses auth.mode: oauth. When either is
	//    missing, exchanger stays nil; the broker pool constructs
	//    basic/bearer authenticators only, and no Hop-2 OAuth resources
	//    exist in this process. See ServerConfig.Hop2OAuthActive for the
	//    full contract.
	var exchanger *tokenexchange.Exchanger
	if cfg.Hop2OAuthActive() {
		exchanger, err = newTokenExchanger(cfg.BrokerOAuth)
		if err != nil {
			slog.Error("token exchanger construction failed",
				slog.String("error", err.Error()))
			os.Exit(1)
		}
		defer func() {
			if closeErr := exchanger.Close(); closeErr != nil {
				slog.Warn("closing token exchanger on shutdown",
					slog.String("error", closeErr.Error()))
			}
		}()
	}

	// Must precede pool creation: the SEMP recorder must exist before broker
	// clients are built. nil when metrics are off or the build fails.
	var metricsProvider *metrics.Provider
	var toolMetrics *metrics.ToolMetrics
	var sempMetrics *metrics.SEMPMetrics
	var metricsBuildErr error
	// brokerTracker is always active; gauges are only registered when metrics are enabled.
	brokerTracker := health.NewBrokerTracker()
	if metrics.Enabled(cfg.Observability) {
		if metricsProvider, metricsBuildErr = metrics.New(version.Version(), res, cfg.Observability); metricsBuildErr != nil {
			slog.Error("metrics provider build failed", slog.String("error", metricsBuildErr.Error()))
		} else {
			if tm, tmErr := metricsProvider.ToolMetrics(); tmErr != nil {
				slog.Error("tool metrics unavailable", slog.String("error", tmErr.Error()))
			} else {
				toolMetrics = tm
			}
			if sm, smErr := metricsProvider.SEMPMetrics(); smErr != nil {
				slog.Error("SEMP metrics unavailable", slog.String("error", smErr.Error()))
			} else {
				sempMetrics = sm
			}
			if _, bmErr := metricsProvider.BrokerMetrics(brokerTracker.SnapshotForMetrics); bmErr != nil {
				slog.Error("broker reachability metrics unavailable", slog.String("error", bmErr.Error()))
			}
			if mlErr := metricsProvider.MetricsListenerExposure(cfg.MetricsListenerWiderThanMCP()); mlErr != nil {
				slog.Error("metrics listener exposure gauge unavailable", slog.String("error", mlErr.Error()))
			}
			// The snapshot reports the breaker disabled when it is configured
			// off, and the collection callback then observes nothing, so the
			// metric family stays absent rather than reporting a false state.
			if exchanger != nil {
				if _, cbmErr := metricsProvider.TokenExchangeBreakerMetrics(exchanger.BreakerStateSnapshot); cbmErr != nil {
					slog.Error("token exchange circuit breaker metrics unavailable", slog.String("error", cbmErr.Error()))
				}
			}
		}
		warnIfOTLPEndpointUnset(cfg.Observability)
	}

	// mcp_panic_recovered_total{boundary} (SOL-154037): the one counter both
	// request-path recovery nets increment — recovery.HTTPMiddleware (wrapped
	// around the mux by buildRootHandler below) and withRecovery (installed by
	// RegisterWithServer below). Both reach it as process state rather than
	// through a parameter; see the package doc on internal/observability/panics
	// for why. Registered here, immediately after the provider itself is
	// built and well before tool registration, the mux, or startServer below
	// — so there is no window in which a request could be served before the
	// counter exists. With no provider (metrics off, or its build failed)
	// the counter is never registered and both sites' increments are no-ops.
	// Recovery itself is unconditional either way, so a failure here costs a
	// signal, not a safety net.
	if metricsProvider != nil {
		if err := panics.Register(metricsProvider.MeterProvider()); err != nil {
			slog.Error("panic counter unavailable: registration failed", slog.String("error", err.Error()))
		}
	}

	// Security counters (SOL-152099); nil means off.
	securityMetrics := buildSecurityMetrics(cfg, metricsProvider)

	// mcp_audit_events_dropped_total (SOL-154569): audit.EmitDrop reaches it
	// as process state, like the panic counter above and for the same reason
	// (see audit.SetDropRecorder). Installed here, before any tool or auth
	// wiring, so no audit record can drop before the counter exists. nil
	// (metrics off, or registration failed) leaves the recorder unset and the
	// audit_drop record as the only drop signal.
	if am := buildAuditMetrics(metricsProvider); am != nil {
		audit.SetDropRecorder(am)
	}

	// 4. Create broker pool
	pool := semp.NewBrokerPool(cfg, exchanger,
		semp.WithSEMPMetrics(sempMetrics),
		semp.WithBrokerResultHook(brokerTracker.RecordBrokerResult),
	)
	// Release per-broker rate-limiter tickers (and any other client-held
	// resources) on the normal shutdown path. The defer fires after main()
	// returns — i.e. after httpServer.Shutdown completes — so no in-flight
	// tool call holds a Sender when pool.Close iterates clients. Earlier
	// os.Exit(1) paths in main() bypass this defer; that is acceptable
	// because process exit reaps the resources anyway. Close is idempotent
	// (see TestBrokerPool_Close_*).
	defer pool.Close()
	slog.Info("created broker pool",
		slog.Any("broker_aliases", pool.Aliases()))

	// Interim saturation signal (SOL-153443): periodically log how full each
	// broker's in-flight semaphore is, so an operator can tell "we are pacing or
	// shedding to protect this broker" from "something else is slow". Off unless
	// OBS_SATURATION_EVENTS_ENABLED is set; StartOccupancyReporter starts no
	// goroutine in that case.
	//
	// The cadence reuses observability.otel_self_stats_interval_s, which is
	// already defined as how often the server reports on itself; occupancy is
	// exactly that kind of self-statistic and does not warrant a second knob.
	//
	// Stopped before pool.Close so the reporter cannot read a semaphore through
	// a client the pool is tearing down. Defers run last-in-first-out, so this
	// one, registered after the pool's, fires first.
	stopOccupancyReporter := health.StartOccupancyReporter(
		cfg.Observability,
		time.Duration(cfg.Observability.OTelSelfStatsIntervalS)*time.Second,
		pool.OccupancySnapshot,
	)
	defer stopOccupancyReporter()

	// 5. Load embedded composite tool definitions
	compositeTools, err := composite.LoadTools(definitions.FS, "tools.yaml")
	if err != nil {
		slog.Error("failed to load composite tools", slog.String("error", err.Error()))
		os.Exit(1)
	}
	slog.Info("loaded composite tool definitions",
		slog.Int("tool_count", len(compositeTools)))

	// Cross-check that every postProcess handler's RequiredFields are covered
	// by its tool's step `select:` clauses. Catches SEMP field-name drift
	// (e.g. bindSuccessCount vs bindCount) at boot rather than first call.
	// The handlers package was registered via blank import above, so the
	// postprocess registry is populated before this runs.
	if err := composite.ValidatePostProcess(compositeTools); err != nil {
		slog.Error("composite tool postProcess validation failed", slog.String("error", err.Error()))
		os.Exit(1)
	}

	// 6. Create composite executor
	executor := composite.NewCompositeExecutor(operations)

	// 7. Create MCP server
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "solace-broker-mcp",
		Version: version.Version(),
	}, newServerOptions(cfg))

	// 8. Create the tool manager and register every tool the server exposes.
	// All registrations happen in one block so the log line below is a
	// reliable phase boundary — anything before it is registered, anything
	// after it sees a fully-loaded server.
	// The audit log is the manager's only observability dependency beyond
	// metrics: with it on, a destructive tool call emits an audit record
	// instead of the bare WARN (SOL-152096). Off by default, per the
	// door-closing policy.
	mgr := tools.NewToolManagerFromComposite(pool, compositeTools, executor,
		tools.WithToolMetrics(toolMetrics),
		tools.WithSecurityMetrics(securityMetrics),
		tools.WithAuditLog(audit.Enabled(cfg.Observability)))
	registerSEMPv1Tools(mgr)
	registerMixedTools(mgr)

	// Compile the tool-authorization policy. buildToolPolicy owns the
	// gate-and-compile decision so the "enabled ⟺ policy non-nil" invariant
	// is a tested postcondition of one function. The guard below defends
	// against a future refactor breaking that postcondition — silent
	// fail-open on a security switch is the SOL-149989 failure class.
	policy, err := buildToolPolicy(cfg)
	if err != nil {
		slog.Error("tool authorization startup failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
	if config.ToolAuthorizationEnabled(cfg) && policy == nil {
		slog.Error("tool authorization is enabled in config but no policy was compiled — refusing to start rather than silently bypass authorization")
		os.Exit(1)
	}

	// Pull the configured groups claim name for the missing-claim audit
	// event. applyDefaults guarantees GroupsClaimName is non-nil whenever
	// the tool_authorization block is non-nil, so this dereference is safe
	// under the same gate that produced a non-nil policy. When RBAC is
	// disabled the string is unused by RegisterWithServer.
	var groupsClaimName string
	if policy != nil {
		groupsClaimName = *cfg.MCPClientAuth.ToolAuthorization.GroupsClaimName
	}

	// list-brokers and describe-semp-schema take no broker parameter and
	// resolve no SEMP client (Metadata.NoBroker), so they register into mgr
	// — not directly on server — like every other tool (SOL-153693): "no
	// broker parameter" is a first-class case of the one registration path,
	// not a reason to bypass ToolManager and its input validation. Both run
	// BEFORE RegisterWithServer so they are already in mgr.Handlers() when
	// that single pass builds the server's tool set. RBAC exemption for both
	// (IsExemptFromToolAuthorization) is still honoured — RegisterWithServer
	// skips the policy wrapper for them explicitly now, rather than that
	// exemption falling out of being registered outside its loop.
	tools.RegisterListBrokers(mgr, pool)
	if err := tools.RegisterDescribeSempSchema(mgr, specs.FS); err != nil {
		slog.Error("failed to register describe-semp-schema tool",
			slog.String("error", err.Error()))
		os.Exit(1)
	}

	tools.RegisterWithServer(mgr, server, pool, cfg.EnableWriteTools, policy, groupsClaimName)
	slog.Info("tool registration complete",
		slog.Bool("enable_write_tools", cfg.EnableWriteTools))

	// Validate every configured tool name now that both registrations have
	// populated mgr. An admin typo would silently produce a grant that never
	// takes effect at request time; catching it at startup is fatal by
	// design. EnableWriteTools is the same value RegisterWithServer was given
	// above, so the validator sees the tool set the server actually exposes
	// and can WARN on grants the write gate renders inert. Skipped when RBAC
	// is off.
	if policy != nil {
		if err := tools.ValidatePolicyToolNames(*cfg.MCPClientAuth.ToolAuthorization, mgr, cfg.EnableWriteTools); err != nil {
			slog.Error("tool authorization startup failed", slog.String("error", err.Error()))
			os.Exit(1)
		}
		slog.Info("tool authorization is enabled",
			slog.Any("policy", policy))
	} else {
		// Announce the RBAC posture with the reason so startup logs are
		// unambiguous. Config validator rejects a block outside oauth mode
		// and requires enabled to be set in oauth mode, so exactly two
		// disabled paths remain: non-oauth mode, or oauth with enabled:false.
		if cfg.MCPClientAuth.Mode == config.AuthModeOAuth {
			slog.Info("tool authorization is disabled (enabled=false in config)")
		} else {
			slog.Info("tool authorization is disabled",
				slog.String("auth_mode", cfg.MCPClientAuth.Mode))
		}
	}

	installRequestMiddleware(server, cfg, policy, groupsClaimName)

	slog.Info("all tools registered")

	// 9. Set up HTTP routes
	//
	// readiness backs /readyz. It starts in the "starting" state; we mark it
	// initialized once the server begins listening (below). It is decoupled from
	// the broker and is NOT flag-gated.
	readiness := health.NewReadinessState()
	mux := buildMux(readiness)

	// The metrics provider flush (SOL-153884) and the tracer provider flush
	// (SOL-152420) both register below, via registerShutdownHooks; the OTLP
	// metrics-egress flush (Story 46, SOL-152418) follows once that lands.
	shutdownHooks := hooks.NewRegistry()

	// Create MCP handler
	mcpHandler := mcp.NewStreamableHTTPHandler(func(req *http.Request) *mcp.Server {
		return server
	}, newMCPStreamableOptions(cfg.TransportStateless))

	// Wrap MCP handler with auth middleware. Cross-origin protection wraps
	// this from the OUTSIDE, in buildMCPEndpoint — see that function for why
	// it sits outside auth rather than around mcpHandler here.
	//
	// The audit hook (SOL-152097) is the one wiring point for auth_success/
	// auth_failure emission — audit.NewAuthHook reads the same
	// OBS_AUDIT_LOG_ENABLED flag as tools.WithAuditLog above, so this and the
	// destructive-op audit trail turn on and off together. CountingAuthHook
	// adds mcp_auth_failure_total on the same reason (SOL-152099).
	authedHandler, err := auth.NewAuthMiddleware(cfg, nil, mcpHandler,
		metrics.CountingAuthHook(securityMetrics, audit.NewAuthHook(audit.Enabled(cfg.Observability))))
	if err != nil {
		slog.Error("failed to create auth middleware", slog.String("error", err.Error()))
		os.Exit(1)
	}

	// Stamp a correlation ID immediately OUTSIDE the auth middleware so that an
	// unauthenticated request rejected with 401 still gets a correlation ID
	// attached (ADR-001 ordering). Gated on OBS_CORRELATION_ID_ENABLED: when
	// off, the middleware is not wired and correlation.From returns "".
	correlationEnabled := correlation.Enabled(cfg.Observability)
	slog.Info("correlation-ID middleware wiring",
		slog.Bool("enabled", correlationEnabled))

	// Register authenticated MCP endpoint. buildMCPEndpoint wraps the body
	// limit on the outside so it bounds the request before any layer buffers
	// it; see buildMCPEndpoint for the full layer order and 413 rationale.
	mux.Handle(mcpRoutePath, buildMCPEndpoint(authedHandler, correlationEnabled,
		tracing.Enabled(cfg.Observability), toolMetrics))

	registerMetadataRoutes(mux, cfg)

	// Catch-all: return JSON 404 for any unregistered path. MCP SDK clients
	// probe multiple OAuth discovery endpoints during (re-)authentication
	// (e.g. /.well-known/oauth-authorization-server, /authorize, /register).
	// Go's default plain-text "404 page not found" causes JSON parse errors
	// in those clients. A JSON body lets them fail gracefully.
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"not_found","error_description":"the requested endpoint does not exist"}`)
		slog.Debug("catch-all 404: no route matched", slog.String("method", r.Method), slog.String("path", r.URL.Path))
	}))

	// 10. Wrap the whole mux with panic-recovery as the OUTERMOST handler
	// (ADR-001). Recovery is unconditional. A panic in ANY handler is caught,
	// logged with a structured stack, and returned as a clean 500; the process
	// keeps running. Recovery sits OUTSIDE the per-route correlation middleware
	// wired on /mcp above — different layers, no conflict.
	rootHandler := buildRootHandler(mux)

	// 11. Start server with graceful shutdown
	addr := cfg.BindAddress()
	httpServer := newHTTPServer(addr, rootHandler)

	// Buffered at 2 (SOL-151437) so a rapidly delivered SECOND signal is not
	// dropped in the window between main()'s first receive and the shutdown
	// path arming its own select on this channel. signal.Notify does a
	// non-blocking send, so a full buffer would silently discard the "I mean
	// it, exit now" signal.
	done := make(chan os.Signal, 2)
	signal.Notify(done, os.Interrupt, syscall.SIGTERM)

	serverErr := startServer(httpServer, cfg.TLSCertFile, cfg.TLSKeyFile)

	// Metrics endpoint: start the scrape listener for the provider built above
	// (when the scrape egress is on), registered before SetInitialized so a
	// bind or build failure shows on the first /readyz check. The provider's
	// flush is a shutdown hook, registered below alongside the tracer
	// provider's (registerShutdownHooks).
	wireMetricsEndpoint(cfg, readiness, metricsProvider, metricsBuildErr)

	// Tracing (SOL-152420): does nothing when disabled, or installs the real
	// OTLP-exporting provider when enabled — tracing.New handles both
	// branches internally. The self-observation counters register against
	// the metrics provider's meter provider when one exists (nil otherwise);
	// either way they keep counting, and the periodic INFO fallback
	// (Decision #12) covers the no-meter-provider case. A build failure here
	// is non-fatal: tracing has no listener and no readiness surface of its
	// own, so the server keeps serving without it. Passed the SAME res as
	// metrics above (SOL-152425): this is the anti-drift guarantee — one
	// resource, not two independently constructed ones that could disagree.
	var meterProviderForTracing *sdkmetric.MeterProvider
	if metricsProvider != nil {
		meterProviderForTracing = metricsProvider.MeterProvider()
	}
	tracerProvider, err := tracing.New(cfg.Observability, meterProviderForTracing, res)
	if err != nil {
		// No err.Error(): tracing.New wraps otlptracegrpc.New, whose returned
		// error can echo back OTEL_EXPORTER_OTLP_HEADERS or a malformed
		// endpoint URL — operator-supplied, unaudited text that
		// conventionally carries a collector auth token
		// (docs/internal/secure-logging-rules.md Rule 5), same reasoning as
		// the shutdown-hook failure log below. That covers this err value;
		// it does not by itself close the class, since the SDK's env-var
		// parsing can log the same material through its own global
		// error/log channel before this error even exists — tracing.New
		// routes that channel into slog with no raw text (see
		// installOTelDiagnostics), which is the other half of this.
		slog.Error("tracing unavailable: provider build failed")
	}
	registerShutdownHooks(shutdownHooks, metricsProvider, tracerProvider)

	// Startup is complete and the serving goroutine has been launched:
	// SetInitialized flips /readyz to ready. startServer only starts the
	// goroutine; it does not confirm the listener has bound, so there is a brief
	// window where the socket may not yet be accepting. That is acceptable for
	// MCP-only readiness, which reflects the server's own initialization rather
	// than listener bind state. SetInitialized is idempotent.
	readiness.SetInitialized()

	var startupErr error
	var fromSignal bool
	var receivedSignal os.Signal
	select {
	case sig := <-done:
		// Shutdown signal received: drain before shutting down. The drain (flip
		// /readyz, sleep the propagation window, then graceful shutdown) runs in
		// drainAndShutdown below. SIGTERM (orchestrator-initiated) honors the
		// configured drain window; SIGINT (a local Ctrl-C) skips it via
		// drainDelayForSignal — there is no orchestrator to wait for. The
		// shutdown-timeout context is NOT built here; gracefulShutdown builds it
		// after the drain sleep so Shutdown gets the full budget (see
		// drainAndShutdown / gracefulShutdown).
		fromSignal = true
		receivedSignal = sig
		slog.Info("server shutting down",
			slog.String("reason", "signal"),
			slog.String("signal", sig.String()))
	case startupErr = <-serverErr:
		// Error already logged in startServer. Capture it so future telemetry
		// hooks (e.g., metrics flush, error reporting) have access to the value,
		// then run cleanup before exiting non-zero. This path does NOT drain:
		// the server never began serving traffic, so there is nothing to drain
		// and no orchestrator routing to wait out.
	}

	// The shutdown-timeout budget is a DURATION, not a pre-built context: the
	// shutdown helpers create their own timeout context immediately before
	// srv.Shutdown so the deadline always covers the full budget. On the signal
	// path that context is built AFTER the drain sleep, so the drain delay does
	// not eat into the budget Shutdown gets to drain in-flight requests.
	shutdownTimeout := time.Duration(defaults.DefaultShutdownTimeoutSeconds) * time.Second

	if fromSignal {
		drainDelay := drainDelayForSignal(receivedSignal, time.Duration(cfg.Observability.ShutdownDrainDelayS)*time.Second)
		// Pass the still-registered signal channel so a second SIGINT/SIGTERM
		// during the drain or graceful wait forces an immediate close (SOL-151437).
		_ = drainAndShutdown(httpServer, readiness, drainDelay, shutdownTimeout, done, shutdownHooks)
	} else {
		// Startup-error path never began serving, so there is nothing to drain
		// and no second-signal semantics: pass a nil force channel.
		_ = gracefulShutdown(httpServer, shutdownTimeout, nil, shutdownHooks)
	}

	slog.Info("server stopped")
	if startupErr != nil {
		os.Exit(1)
	}
}

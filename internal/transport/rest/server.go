// SPDX-License-Identifier: AGPL-3.0-or-later

package rest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/bino-bi/sluice/internal/approval"
	"github.com/bino-bi/sluice/internal/datasource"
	"github.com/bino-bi/sluice/internal/identity"
	"github.com/bino-bi/sluice/internal/queryservice"
	"github.com/bino-bi/sluice/internal/transport/httpmw"
	"github.com/bino-bi/sluice/internal/transport/tlsutil"
)

// Config controls the listener, timeouts, and body limits.
type Config struct {
	// Listen is the bind address (host:port). Required.
	Listen string

	// TLS enables HTTPS when non-nil.
	TLS *TLSConfig

	// ReadTimeout, WriteTimeout, IdleTimeout bound the HTTP connection
	// lifecycle. Zero values fall back to MVP defaults (5 s / 60 s / 60 s).
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration

	// MaxBodyBytes caps the /v1/query body. Zero falls back to 1 MiB.
	MaxBodyBytes int64

	// RequestTimeout caps overall request handling (includes queryservice
	// execution). Zero falls back to 60 s.
	RequestTimeout time.Duration

	// ShutdownTimeout bounds graceful-shutdown drain. Zero falls back to
	// 10 s.
	ShutdownTimeout time.Duration

	// Tracing wraps the handler chain in an otel server span. Gated here
	// so disabled deployments pay no wrapping cost.
	Tracing bool

	// ReadyDetails adds the name and the last error of each unhealthy
	// data source to GET /v1/ready.
	ReadyDetails bool
}

// TLSConfig holds the cert/key pair for HTTPS. A non-empty ClientCA
// enables mutual TLS: clients must present a certificate signed by that
// CA. Client certificates gate the transport only — they are not mapped
// to a subject identity.
type TLSConfig struct {
	CertFile string
	KeyFile  string
	ClientCA string
}

// Deps wires the request pipeline dependencies. All non-nil fields are
// required except Logger.
type Deps struct {
	// Service is the queryservice orchestrator shared across transports.
	Service *queryservice.Service

	// Identifier is the identity composite (JWT + API-key + …).
	Identifier identity.Identifier

	// Catalogs lists the attached data sources for GET /v1/catalogs. Nil
	// makes that route answer ERR_INTERNAL, as the MCP tool does.
	Catalogs queryservice.CatalogLister

	// Registry exposes datasource health + schema state for /v1/ready.
	// Nil disables data-source readiness probing (liveness still works).
	Registry *datasource.Registry

	// Approvals handles the public accept/reject capability endpoints and
	// the authenticated status poll. Nil disables those routes.
	Approvals ApprovalGateway

	// GlobalLimiter and PerIPLimiter bound every route that runs identity,
	// ahead of identity resolution. Nil disables the respective bucket.
	GlobalLimiter httpmw.Limiter
	PerIPLimiter  httpmw.Limiter

	// AuthFailed is called for a request that fails the login, with the
	// client address and a fixed reason. Nil means no call.
	AuthFailed func(remoteIP, reason string)

	// Logger receives request/error logs. Nil uses slog.Default.
	Logger *slog.Logger
}

// ApprovalGateway is the subset of the approval broker the REST transport
// needs. Accept/Reject take the capability token; Get is used for the
// owner-authenticated status poll.
type ApprovalGateway interface {
	Accept(id, token, remoteAddr string) (approval.DecisionResult, error)
	Reject(id, token, remoteAddr string) (approval.DecisionResult, error)
	Get(id string) (approval.View, bool)
}

// Server wraps an *http.Server with the chi-like routing and graceful
// shutdown semantics transports share.
type Server struct {
	cfg   Config
	deps  Deps
	srv   *http.Server
	lg    *slog.Logger
	drain *httpmw.Drain
}

// New constructs a Server but does not start listening. Call
// ListenAndServe to bind.
func New(cfg Config, deps Deps) *Server {
	applyDefaults(&cfg)
	lg := deps.Logger
	if lg == nil {
		lg = slog.Default()
	}
	s := &Server{cfg: cfg, deps: deps, lg: lg, drain: httpmw.NewDrain()}
	s.srv = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.drain.Track(s.routes()),
		ReadTimeout:       cfg.ReadTimeout,
		ReadHeaderTimeout: cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		BaseContext:       s.drain.BaseContext,
	}
	return s
}

// Addr reports the server's bind address. Useful in tests that let the
// kernel choose a free port (:0) — call after ListenAndServe has
// populated the listener.
func (s *Server) Addr() string {
	if s.srv == nil {
		return ""
	}
	return s.srv.Addr
}

// Handler returns the composed HTTP handler. Intended for tests that use
// httptest.NewServer rather than ListenAndServe.
func (s *Server) Handler() http.Handler { return s.srv.Handler }

// ListenAndServe binds and serves until ctx is cancelled or a fatal error
// occurs. A cancelled ctx triggers graceful shutdown honouring
// Config.ShutdownTimeout.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if s.cfg.TLS != nil {
		tc, err := tlsutil.Build(tlsutil.Config{
			CertFile: s.cfg.TLS.CertFile,
			KeyFile:  s.cfg.TLS.KeyFile,
			ClientCA: s.cfg.TLS.ClientCA,
		})
		if err != nil {
			return fmt.Errorf("rest: tls: %w", err)
		}
		s.srv.TLSConfig = tc
		if s.cfg.TLS.ClientCA != "" {
			s.lg.InfoContext(ctx, "rest: mTLS enabled — client certificates required",
				slog.String("client_ca", s.cfg.TLS.ClientCA))
		}
	}
	errCh := make(chan error, 1)
	go func() {
		if s.cfg.TLS != nil {
			errCh <- s.srv.ListenAndServeTLS("", "")
			return
		}
		s.lg.WarnContext(ctx, "rest: serving plain HTTP (no TLS configured)",
			slog.String("listen", s.cfg.Listen))
		errCh <- s.srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("rest: listen: %w", err)
		}
		return nil
	case <-ctx.Done():
		return s.Shutdown(context.Background())
	}
}

// Shutdown drains in-flight requests up to ShutdownTimeout. Then it
// cancels the requests that still run, closes the listener and returns
// once their handlers did. A drain timeout is logged, not returned.
func (s *Server) Shutdown(parent context.Context) error {
	s.drain.Shutdown(parent, s.srv, s.cfg.ShutdownTimeout, s.lg, "rest")
	return nil
}

func applyDefaults(cfg *Config) {
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = 5 * time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 60 * time.Second
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 60 * time.Second
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 1 << 20 // 1 MiB
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 60 * time.Second
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}
}

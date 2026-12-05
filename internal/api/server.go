// Package api serves the HTTP surface.
package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/netutil"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/manager"
	"github.com/fangwangme/SmartProxy/internal/state"
	"github.com/fangwangme/SmartProxy/internal/storage"
)

var internalRoutes = map[string]bool{
	"/live":           true,
	"/ready":          true,
	"/health":         true,
	"/metrics":        true,
	"/reload-sources": true,
	"/backup-stats":   true,
}

var forwardingHeaders = []string{
	"X-Forwarded-For",
	"Forwarded",
	"X-Real-IP",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"X-Forwarded-Port",
	"X-Forwarded-By",
}

var loopbackRanges = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
}

// Runtime is the manager surface the HTTP layer reads.
type Runtime interface {
	Config() *config.Config
	Version() string
	Store() *state.Store
	DB() *storage.DB
	DashboardSources() []string
	Ready(context.Context) manager.Readiness
	Handout(string) *state.Handout
	PremiumHandout() *state.Handout
	Backup(context.Context) map[string]any
	Reload(context.Context) (map[string]any, error)
	PendingJobs() map[string]bool
}

// Server is the HTTP front end.
type Server struct {
	manager   Runtime
	logger    *slog.Logger
	staticDir string
	http      *http.Server
	inflight  sync.WaitGroup
}

// New builds a server. staticDir is .local/dist.
func New(m Runtime, staticDir string, logger *slog.Logger) *Server {
	return &Server{manager: m, logger: logger, staticDir: staticDir}
}

// Handler returns the complete middleware and routing stack.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		s.inflight.Add(1)
		defer s.inflight.Done()
		writer.Header().Set("X-Server-Time", time.Now().Format("2006-01-02T15:04:05-07:00"))
		path := normalizePath(request.URL.Path)
		cfg := s.manager.Config()

		s.applyCORS(writer, request, path, cfg.Server.CORSAllowedOrigins)
		if request.Method == http.MethodOptions && strings.HasPrefix(path, "/api/") {
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		if internalRoutes[path] {
			if s.refuseBrowser(writer, request) {
				return
			}
			if !s.internalAllowed(writer, request) {
				return
			}
		} else {
			if !s.externalAllowed(writer, request, cfg.Server.AllowedIPs, cfg.Server.TrustProxyHeaders, cfg.Server.TrustedProxyIPs) {
				return
			}
			if path == "/feedback" {
				if s.refuseBrowser(writer, request) {
					return
				}
			}
		}

		s.route(writer, request, path)
	})
}

func normalizePath(path string) string {
	if path == "/" || path == "" {
		return "/"
	}
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		return "/"
	}
	return trimmed
}

func (s *Server) applyCORS(writer http.ResponseWriter, request *http.Request, path string, allowed []string) {
	if !strings.HasPrefix(path, "/api/") {
		return
	}
	origin := request.Header.Get("Origin")
	if origin == "" {
		return
	}
	for _, candidate := range allowed {
		if candidate == origin {
			writer.Header().Set("Access-Control-Allow-Origin", origin)
			writer.Header().Add("Vary", "Origin")
			if request.Method == http.MethodOptions {
				writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				writer.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			}
			return
		}
	}
}

func (s *Server) refuseBrowser(writer http.ResponseWriter, request *http.Request) bool {
	crossSite := strings.EqualFold(request.Header.Get("Sec-Fetch-Site"), "cross-site")
	if len(request.Header.Values("Origin")) == 0 && !crossSite {
		return false
	}
	writeError(writer, http.StatusForbidden, "Forbidden: browser-originated requests are not accepted here.")
	return true
}

func (s *Server) internalAllowed(writer http.ResponseWriter, request *http.Request) bool {
	remote, ok := parseRemote(request.RemoteAddr)
	if !ok || !isLoopback(remote) || hasForwardingHeaders(request) {
		s.logger.Warn("unauthorized internal API access attempt", "path", request.URL.Path)
		writeError(writer, http.StatusForbidden, "Forbidden: Internal endpoint is only accessible from localhost.")
		return false
	}
	return true
}

func (s *Server) externalAllowed(writer http.ResponseWriter, request *http.Request, allowed []net.IP, trust bool, trusted []net.IP) bool {
	remote, ok := parseRemote(request.RemoteAddr)
	if !ok {
		writeError(writer, http.StatusForbidden, "Forbidden: Your IP is not authorized to access this endpoint.")
		return false
	}
	client := remote
	if trust && containsIP(trusted, remote) {
		chain := request.Header.Get("X-Forwarded-For")
		if chain != "" {
			resolved, ok := resolveForwarded(chain, trusted)
			if !ok {
				writeError(writer, http.StatusForbidden, "Forbidden: Your IP is not authorized to access this endpoint.")
				return false
			}
			client = resolved
		}
	}
	if isLoopback(client) || containsIP(allowed, client) {
		return true
	}
	s.logger.Warn("unauthorized API access attempt", "path", request.URL.Path)
	writeError(writer, http.StatusForbidden, "Forbidden: Your IP is not authorized to access this endpoint.")
	return false
}

func resolveForwarded(chain string, trusted []net.IP) (net.IP, bool) {
	parts := strings.Split(chain, ",")
	parsed := make([]net.IP, len(parts))
	for index, part := range parts {
		ip := net.ParseIP(strings.TrimSpace(part))
		if ip == nil {
			return nil, false
		}
		parsed[index] = ip
	}
	for index := len(parsed) - 1; index >= 0; index-- {
		if !containsIP(trusted, parsed[index]) {
			return parsed[index], true
		}
	}
	if len(parsed) == 0 {
		return nil, false
	}
	return parsed[0], true
}

func parseRemote(remoteAddr string) (net.IP, bool) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return nil, false
	}
	return ip, true
}

func isLoopback(ip net.IP) bool {
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	address = address.Unmap()
	for _, prefix := range loopbackRanges {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func containsIP(list []net.IP, ip net.IP) bool {
	for _, candidate := range list {
		if candidate.Equal(ip) {
			return true
		}
	}
	return false
}

func hasForwardingHeaders(request *http.Request) bool {
	for _, name := range forwardingHeaders {
		if len(request.Header.Values(name)) > 0 {
			return true
		}
	}
	return false
}

func writeJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(payload)
}

func writeError(writer http.ResponseWriter, status int, message string) {
	writeJSON(writer, status, map[string]string{"error": message})
}

// ListenAndServe binds the configured port with bounded timeouts.
func (s *Server) ListenAndServe(port, connectionLimit int) error {
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return err
	}
	listener = netutil.LimitListener(listener, connectionLimit)
	s.http = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 * 1024,
	}
	s.logger.Info("serving", "address", listener.Addr().String())
	return s.http.Serve(listener)
}

// Shutdown drains HTTP requests.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.http == nil {
		return nil
	}
	return s.http.Shutdown(ctx)
}

// WaitInflight waits for handler goroutines until the context ends.
func (s *Server) WaitInflight(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		s.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Close force-closes connections that outlived the drain budget.
func (s *Server) Close() {
	if s.http != nil {
		_ = s.http.Close()
	}
}

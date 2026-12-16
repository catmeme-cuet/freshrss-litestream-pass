package health

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

type State int32

const (
	Starting State = iota
	Installing
	Running
	Maintenance
	Stopping
)

type Server struct {
	state          atomic.Int32
	Proxy          *httputil.ReverseProxy
	Listen         string
	ExternalBase   string
	InstallAllowed []*net.IPNet
	InstallToken   string
	ready          atomic.Bool
	http           *http.Server
}

func New(target string) (*Server, error) { return NewWithExternal(target, "") }

// NewWithExternal pins the public origin when configured and never trusts
// client-supplied forwarding headers. The proxy connection to Apache is local
// HTTP, so its scheme must not be used as the browser-facing scheme.
func NewWithExternal(target, externalBase string) (*Server, error) {
	u, e := url.Parse(target)
	if e != nil || u.Scheme != "http" || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("invalid local proxy target")
	}
	var external *url.URL
	if externalBase != "" {
		external, e = url.Parse(externalBase)
		if e != nil || (external.Scheme != "https" && external.Scheme != "http") || external.Host == "" || external.User != nil || external.RawQuery != "" || external.Fragment != "" {
			return nil, fmt.Errorf("invalid external base URL")
		}
	}
	p := httputil.NewSingleHostReverseProxy(u)
	defaultDirector := p.Director
	p.Director = func(out *http.Request) {
		in := out.Clone(out.Context())
		defaultDirector(out) // preserves path encoding, query and API routing
		out.Host = in.Host
		for _, key := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Forwarded-Prefix", "Forwarded", "Remote-User", "X-WebAuth-User"} {
			out.Header.Del(key)
		}
		// Never trust client forwarding or external-auth headers. The configured
		// BASE_URL is the canonical public origin in this single-domain MVP.
		if external != nil {
			out.Header.Set("X-Forwarded-Host", external.Host)
			out.Header.Set("X-Forwarded-Proto", external.Scheme)
			if external.Port() != "" {
				out.Header.Set("X-Forwarded-Port", external.Port())
			}
		} else {
			out.Header.Set("X-Forwarded-Host", in.Host)
			if in.TLS != nil {
				out.Header.Set("X-Forwarded-Proto", "https")
			} else {
				out.Header.Set("X-Forwarded-Proto", "http")
			}
		}
	}
	s := &Server{Proxy: p, Listen: ":8080", ExternalBase: externalBase}
	s.state.Store(int32(Starting))
	return s, nil
}
func (s *Server) SetState(v State) {
	s.state.Store(int32(v))
	s.ready.Store(v == Running || v == Installing)
}
func (s *Server) State() State { return State(s.state.Load()) }
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health/live":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
			return
		case "/health/ready":
			if s.ready.Load() {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(stateName(s.State()) + "\n"))
			} else {
				http.Error(w, "maintenance", http.StatusServiceUnavailable)
			}
			return
		}
		if s.State() == Installing {
			if !s.allowedInstaller(r.RemoteAddr) {
				http.Error(w, "installer access denied", http.StatusForbidden)
				return
			}
			if s.authorizedInstaller(r) {
				http.SetCookie(w, &http.Cookie{Name: "frss_install", Value: s.InstallToken, Path: "/i/", HttpOnly: true, Secure: strings.HasPrefix(s.ExternalBase, "https://"), SameSite: http.SameSiteStrictMode, MaxAge: 1800})
				if r.URL.Query().Has("install_token") {
					clean := *r.URL
					q := clean.Query()
					q.Del("install_token")
					clean.RawQuery = q.Encode()
					http.Redirect(w, r, clean.String(), http.StatusSeeOther)
					return
				}
			}
			if !s.authorizedInstallerCookie(r) {
				http.Error(w, "open /i/?install_token=<INSTALL_TOKEN> from the trusted ingress", http.StatusUnauthorized)
				return
			}
		}
		if s.State() == Maintenance || s.State() == Starting || s.State() == Stopping {
			http.Error(w, "service temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		// Do not expose internal manager endpoints or data paths through the proxy.
		if strings.HasPrefix(r.URL.Path, "/data") || strings.HasPrefix(r.URL.Path, "/internal") || strings.HasPrefix(r.URL.Path, "/litestream") {
			http.NotFound(w, r)
			return
		}
		s.Proxy.ServeHTTP(w, r)
	})
}
func (s *Server) authorizedInstaller(r *http.Request) bool {
	if s.InstallToken == "" {
		return false
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.URL.Query().Has("install_token") {
		token = r.URL.Query().Get("install_token")
	}
	return len(token) == len(s.InstallToken) && subtle.ConstantTimeCompare([]byte(token), []byte(s.InstallToken)) == 1
}
func (s *Server) authorizedInstallerCookie(r *http.Request) bool {
	cookie, err := r.Cookie("frss_install")
	return err == nil && s.InstallToken != "" && len(cookie.Value) == len(s.InstallToken) && subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.InstallToken)) == 1
}

func (s *Server) allowedInstaller(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, cidr := range s.InstallAllowed {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func stateName(s State) string {
	switch s {
	case Starting:
		return "starting"
	case Installing:
		return "installing"
	case Running:
		return "running"
	case Maintenance:
		return "maintenance"
	case Stopping:
		return "stopping"
	}
	return "unknown"
}
func (s *Server) Serve() error {
	s.http = &http.Server{Addr: s.Listen, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, // Keep WriteTimeout disabled: FreshRSS imports and proxy streams may be long-lived.
		WriteTimeout: 0, IdleTimeout: 120 * time.Second}
	return s.http.ListenAndServe()
}
func (s *Server) Shutdown(ctx context.Context) error {
	s.SetState(Stopping)
	if s.http == nil {
		return nil
	}
	return s.http.Shutdown(ctx)
}

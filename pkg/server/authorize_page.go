package server

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// authorizePageRule is the reason /authorize gives when it is off.
const authorizePageRule = "the /authorize page approves access without signing anyone in, so it is served only by a server that is known to listen on a loopback address; the owner can issue app tokens with POST /v1/tokens"

// WithAuthorizePage serves the development consent page at /authorize. The page
// signs nobody in, so whoever reaches it can approve access to any database.
// listenAddr is the address the server listens on, in the form of
// http.Server.Addr; its host must be localhost or a loopback IP. An empty host,
// 0.0.0.0 and [::] are every interface, and a Unix socket is reached by a browser
// only through a proxy, so they are refused, and so is a loopback address with a
// WithPublicOrigin that is not loopback.
//
// A handler is not told where it is served, so the page is off without this
// option. When the address is refused, NewChecked returns the reason, while New
// leaves the page off and serves everything else. The option has no effect
// without WithAuth, and /token and /v1/tokens do not depend on it.
//
// A request that a proxy visibly forwarded is refused too. A proxy that sends
// neither its public Host nor a forwarding header cannot be told from a local
// client: do not pass this option to a server behind one.
func WithAuthorizePage(listenAddr string) Option {
	return func(s *Server) {
		s.authorizePage = true
		s.authorizeListenAddr = listenAddr
	}
}

// validateAuthorizePage returns why the requested page cannot be served, or nil.
func (s *Server) validateAuthorizePage() error {
	if !s.authorizePage {
		return nil
	}
	if !isLoopbackAddr(s.authorizeListenAddr) {
		return fmt.Errorf("listen address %q: %s", s.authorizeListenAddr, authorizePageRule)
	}
	if s.publicOrigin != "" {
		if origin, err := url.Parse(s.publicOrigin); err != nil || !isLoopbackHost(origin.Hostname()) {
			return fmt.Errorf("public origin %q: %s", s.publicOrigin, authorizePageRule)
		}
	}
	return nil
}

// servesAuthorizePage reports whether r may use the page: it is on, and nothing
// about r shows that it came from outside this machine. An embedder may call the
// handler with a request of its own, which has no Host and no connection.
func (s *Server) servesAuthorizePage(r *http.Request) bool {
	if !s.authorizePage || s.authorizePageErr != nil {
		return false
	}
	if local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && !isLoopbackAddr(local.String()) {
		return false
	}
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host"} {
		if r.Header.Get(name) != "" {
			return false
		}
	}
	return r.Host == "" || isLoopbackHost((&url.URL{Host: r.Host}).Hostname())
}

// authorizePageOnly guards a handler of the page.
func (s *Server) authorizePageOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.servesAuthorizePage(r) {
			writeError(w, http.StatusForbidden, "authorize_disabled", authorizePageRule)
			return
		}
		next(w, r)
	}
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && isLoopbackHost(host)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

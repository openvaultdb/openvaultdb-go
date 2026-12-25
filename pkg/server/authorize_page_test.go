package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvaultdb/openvaultdb-go/pkg/auth"
	"github.com/openvaultdb/openvaultdb-go/pkg/core"
	"github.com/openvaultdb/openvaultdb-go/pkg/mount"
	"github.com/openvaultdb/openvaultdb-go/pkg/server"
)

const consentForm = "client_id=app&redirect_uri=http%3A%2F%2Flocalhost%3A1%2Fcb&db=dev&capabilities=records%3Aread&decision=approve"

// consentFixture is an auth-enabled data server and its grant store.
func consentFixture(t *testing.T, opts ...server.Option) (*server.Server, *auth.Store) {
	t.Helper()
	manifestPath := filepath.Join(t.TempDir(), "db.yaml")
	if err := os.WriteFile(manifestPath, []byte("database:\n  id: dev\n  schema_mode: schemaless\nstorage:\n  engine: ingitdb\n  path: ./data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := mount.File(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	opts = append([]server.Option{server.WithAuth(&auth.Config{OwnerToken: ownerToken, Store: store})}, opts...)
	return server.New("test", map[string]*core.Database{"dev": db}, opts...), store
}

// serveOn serves handler on a real listener bound to address and returns the
// base URL a client on this machine reaches it at.
func serveOn(t *testing.T, handler http.Handler, address string) string {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", address, err)
	}
	ts := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	ts.Start()
	t.Cleanup(ts.Close)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return "http://127.0.0.1:" + port
}

func consentRequest(method, target string) *http.Request {
	if method == http.MethodGet {
		return httptest.NewRequest(method, target+"/authorize?"+consentForm, nil)
	}
	r := httptest.NewRequest(method, target+"/authorize", strings.NewReader(consentForm))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

// assertNoConsent fails unless both methods of /authorize are refused with the
// reason, no code is issued and discovery does not advertise the page.
func assertNoConsent(t *testing.T, do func(*http.Request) *http.Response) {
	t.Helper()
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		resp := do(consentRequest(method, "http://127.0.0.1"))
		var body struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || body.Error.Code != "authorize_disabled" ||
			!strings.Contains(body.Error.Message, "loopback") {
			t.Errorf("%s /authorize: %d %+v, want a 403 that names the loopback rule", method, resp.StatusCode, body)
		}
		if location := resp.Header.Get("Location"); location != "" {
			t.Errorf("%s /authorize issued a code: %s", method, location)
		}
	}
	doc := discoveryOf(t, do)
	if _, advertised := doc["authorizeEndpoint"]; advertised {
		t.Errorf("discovery advertises the page that is off: %v", doc)
	}
	if doc["authEnabled"] != true || doc["tokenEndpoint"] != "/token" {
		t.Errorf("discovery lost the token endpoint: %v", doc)
	}
}

func discoveryOf(t *testing.T, do func(*http.Request) *http.Response) map[string]any {
	t.Helper()
	resp := do(httptest.NewRequest(http.MethodGet, "http://127.0.0.1/.well-known/openvaultdb", nil))
	defer func() { _ = resp.Body.Close() }()
	doc := map[string]any{}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func inProcess(handler http.Handler) func(*http.Request) *http.Response {
	return func(r *http.Request) *http.Response {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result()
	}
}

// overNetwork sends the request to base, keeping its headers and Host unless
// the Host is the placeholder 127.0.0.1.
func overNetwork(t *testing.T, base string) func(*http.Request) *http.Response {
	t.Helper()
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	return func(r *http.Request) *http.Response {
		r.RequestURI = ""
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		if r.Host == "127.0.0.1" {
			r.Host = target.Host
		}
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
}

// Without a stated listen address nothing proves that only this machine reaches
// the server, so the page that signs nobody in is off.
func TestAuthorizePage_OffWhenNoListenAddressIsStated(t *testing.T) {
	t.Run("embedded handler", func(t *testing.T) {
		s, _ := consentFixture(t)
		assertNoConsent(t, inProcess(s.Handler()))
	})
	t.Run("listener on every interface", func(t *testing.T) {
		s, _ := consentFixture(t)
		assertNoConsent(t, overNetwork(t, serveOn(t, s.Handler(), "0.0.0.0:0")))
	})
}

// Turning the page off leaves the rest of the token API as it was: a code that
// is already out can be exchanged, tokens work, and the owner can issue more.
func TestAuthorizePage_OffKeepsTokensWorking(t *testing.T) {
	s, store := consentFixture(t)
	do := inProcess(s.Handler())
	caps, err := auth.ParseCapabilities("records:read")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CreateGrant(&auth.Grant{DatabaseID: "dev", Capabilities: caps}, "ovdb_issued_before"); err != nil {
		t.Fatal(err)
	}
	store.PutCode("code-1", "app", "http://localhost:1/cb", "dev", caps)

	exchange := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader("grant_type=authorization_code&code=code-1&client_id=app"))
	exchange.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := do(exchange)
	var token struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&token)
	if resp.StatusCode != http.StatusOK || token.AccessToken == "" {
		t.Fatalf("/token: %d %+v", resp.StatusCode, token)
	}
	create := httptest.NewRequest(http.MethodPost, "/v1/tokens", strings.NewReader(`{"databaseId":"dev","capabilities":["records:read"]}`))
	create.Header.Set("Authorization", "Bearer "+ownerToken)
	resp = do(create)
	var created struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	if resp.StatusCode != http.StatusCreated || created.Token == "" {
		t.Fatalf("/v1/tokens: %d %+v", resp.StatusCode, created)
	}
	for name, bearer := range map[string]string{"issued before": "ovdb_issued_before", "exchanged": token.AccessToken, "owner-issued": created.Token} {
		query := httptest.NewRequest(http.MethodPost, "/v1/databases/dev/query", strings.NewReader(`{"collection":"notes"}`))
		query.Header.Set("Authorization", "Bearer "+bearer)
		if resp = do(query); resp.StatusCode != http.StatusOK {
			t.Errorf("%s token: %d", name, resp.StatusCode)
		}
	}
}

func assertConsent(t *testing.T, do func(*http.Request) *http.Response) {
	t.Helper()
	page := do(consentRequest(http.MethodGet, "http://127.0.0.1"))
	_ = page.Body.Close()
	if page.StatusCode != http.StatusOK {
		t.Errorf("GET /authorize: %d", page.StatusCode)
	}
	decision := do(consentRequest(http.MethodPost, "http://127.0.0.1"))
	_ = decision.Body.Close()
	if decision.StatusCode != http.StatusFound || !strings.Contains(decision.Header.Get("Location"), "code=") {
		t.Errorf("POST /authorize: %d %s", decision.StatusCode, decision.Header.Get("Location"))
	}
	if doc := discoveryOf(t, do); doc["authorizeEndpoint"] != "/authorize" {
		t.Errorf("discovery does not advertise the page: %v", doc)
	}
}

func TestAuthorizePage_LoopbackListenAddress(t *testing.T) {
	for _, address := range []string{"127.0.0.1:6832", "127.8.9.1:80", "localhost:6832", "LOCALHOST:0", "[::1]:6832", "[::ffff:127.0.0.1]:80"} {
		t.Run(address, func(t *testing.T) {
			s, _ := consentFixture(t, server.WithAuthorizePage(address))
			assertConsent(t, overNetwork(t, serveOn(t, s.Handler(), "127.0.0.1:0")))
		})
	}
	t.Run("with a loopback public origin", func(t *testing.T) {
		s, _ := consentFixture(t, server.WithAuthorizePage("127.0.0.1:6832"), server.WithPublicOrigin("http://localhost:6832"))
		assertConsent(t, inProcess(s.Handler()))
	})
	// Names under .localhost are reserved for this machine (RFC 6761).
	for _, host := range []string{"localhost:6832", "ovdb.localhost:6832", "OVDB.LocalHost", "a.b.localhost"} {
		t.Run("Host "+host, func(t *testing.T) {
			s, _ := consentFixture(t, server.WithAuthorizePage("127.0.0.1:6832"), server.WithPublicOrigin("http://"+host))
			do := inProcess(s.Handler())
			assertConsent(t, func(r *http.Request) *http.Response {
				r.Host = host
				if r.Header.Get("Origin") != "" {
					r.Header.Set("Origin", "http://"+host)
				}
				return do(r)
			})
		})
	}
	// An embedder that signs people in itself runs the page with a request it
	// builds, which has no Host.
	t.Run("in-process request without a Host", func(t *testing.T) {
		s, _ := consentFixture(t, server.WithAuthorizePage("127.0.0.1:6832"))
		do := inProcess(s.Handler())
		assertConsent(t, func(r *http.Request) *http.Response {
			r.Host = ""
			return do(r)
		})
	})
}

func TestAuthorizePage_CannotBeFramed(t *testing.T) {
	s, _ := consentFixture(t, server.WithAuthorizePage("127.0.0.1:6832"))
	page := inProcess(s.Handler())(consentRequest(http.MethodGet, "http://127.0.0.1"))
	_ = page.Body.Close()
	if got := page.Header.Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
		t.Errorf("Content-Security-Policy = %q", got)
	}
	if got := page.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q", got)
	}
}

func TestAuthorizePage_RefusedListenAddress(t *testing.T) {
	for name, opts := range map[string][]server.Option{
		"every IPv4 interface": {server.WithAuthorizePage("0.0.0.0:6832")},
		"every IPv6 interface": {server.WithAuthorizePage("[::]:6832")},
		"no host":              {server.WithAuthorizePage(":6832")},
		"empty":                {server.WithAuthorizePage("")},
		"private address":      {server.WithAuthorizePage("192.168.1.10:6832")},
		"public IPv6 address":  {server.WithAuthorizePage("[2001:db8::1]:6832")},
		"host name":            {server.WithAuthorizePage("vault.example:6832")},
		"name under localhost": {server.WithAuthorizePage("ovdb.localhost:6832")},
		"Unix socket":          {server.WithAuthorizePage("/run/ovdb.sock")},
		"public origin":        {server.WithAuthorizePage("127.0.0.1:6832"), server.WithPublicOrigin("https://vault.example")},
		"unreadable origin":    {server.WithPublicOrigin("http://[::1"), server.WithAuthorizePage("127.0.0.1:6832")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := server.NewChecked("test", nil, opts...); err == nil || !strings.Contains(err.Error(), "loopback") {
				t.Errorf("NewChecked: %v, want the reason", err)
			}
			s, _ := consentFixture(t, opts...)
			assertNoConsent(t, inProcess(s.Handler()))
		})
	}
	if _, err := server.NewChecked("test", nil, server.WithAuthorizePage("127.0.0.1:6832")); err != nil {
		t.Errorf("NewChecked with a loopback address: %v", err)
	}
}

// The stated address is loopback, but the request shows that it came from
// outside this machine.
func TestAuthorizePage_RefusesForwardedRequests(t *testing.T) {
	s, _ := consentFixture(t, server.WithAuthorizePage("127.0.0.1:6832"))
	for name, change := range map[string]func(*http.Request){
		"public Host":      func(r *http.Request) { r.Host = "vault.example" },
		"Host with a port": func(r *http.Request) { r.Host = "192.168.1.10:6832" },
		"empty first value": func(r *http.Request) {
			r.Header["X-Forwarded-For"] = []string{"", "203.0.113.7"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			do := overNetwork(t, serveOn(t, s.Handler(), "127.0.0.1:0"))
			assertNoConsent(t, func(r *http.Request) *http.Response {
				change(r)
				return do(r)
			})
		})
	}
	// A header counts when it is there, whatever its value.
	for _, header := range []string{
		"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "x-forwarded-server",
		"X-Real-IP", "Via", "CF-Connecting-IP",
	} {
		for _, value := range []string{"203.0.113.7", ""} {
			t.Run(fmt.Sprintf("%s %q", header, value), func(t *testing.T) {
				do := overNetwork(t, serveOn(t, s.Handler(), "127.0.0.1:0"))
				assertNoConsent(t, func(r *http.Request) *http.Response {
					r.Header.Set(header, value)
					return do(r)
				})
			})
		}
	}
	for name, local := range map[string]net.Addr{
		"other interface": &net.TCPAddr{IP: net.IPv4(192, 168, 1, 10), Port: 6832},
		"Unix socket":     &net.UnixAddr{Name: "/run/ovdb.sock", Net: "unix"},
	} {
		t.Run(name, func(t *testing.T) {
			do := inProcess(s.Handler())
			assertNoConsent(t, func(r *http.Request) *http.Response {
				return do(r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, local)))
			})
		})
	}
}

// A page on another site, or on another port of localhost, can make the browser
// send the approval form. The consent page itself and clients that are not
// browsers can still approve.
func TestAuthorizePage_ApprovalFromAnotherOrigin(t *testing.T) {
	s, _ := consentFixture(t, server.WithAuthorizePage("127.0.0.1:6832"))
	base := serveOn(t, s.Handler(), "127.0.0.1:0")
	do := overNetwork(t, base)
	for _, tt := range []struct {
		name, header, value string
		want                int
	}{
		{"cross-site", "Sec-Fetch-Site", "cross-site", http.StatusForbidden},
		{"other port of localhost", "Sec-Fetch-Site", "same-site", http.StatusForbidden},
		{"other origin in an old browser", "Origin", "https://evil.example", http.StatusForbidden},
		{"the page itself", "Sec-Fetch-Site", "same-origin", http.StatusFound},
		{"the page itself in an old browser", "Origin", base, http.StatusFound},
		{"not a browser", "Accept", "*/*", http.StatusFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := consentRequest(http.MethodPost, "http://127.0.0.1")
			r.Header.Set(tt.header, tt.value)
			resp := do(r)
			_ = resp.Body.Close()
			if resp.StatusCode != tt.want || strings.Contains(resp.Header.Get("Location"), "code=") != (tt.want == http.StatusFound) {
				t.Errorf("status %d, Location %q, want %d", resp.StatusCode, resp.Header.Get("Location"), tt.want)
			}
		})
	}
	// An app on another site sends the person to the page with a link.
	r := consentRequest(http.MethodGet, "http://127.0.0.1")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp := do(r); resp.StatusCode != http.StatusOK {
		t.Errorf("link from another site: %d", resp.StatusCode)
	}
}

// A code of the page is worth a token, so it is exchanged only on a loopback
// Host, as DNS rebinding sends its own. The refusal does not spend the code, and
// codes that an embedder issues itself are not affected.
func TestAuthorizePage_CodeIsExchangedOnLoopbackHostOnly(t *testing.T) {
	s, store := consentFixture(t, server.WithAuthorizePage("127.0.0.1:6832"))
	do := overNetwork(t, serveOn(t, s.Handler(), "127.0.0.1:0"))
	exchange := func(code, host string) int {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/token",
			strings.NewReader(url.Values{"code": {code}, "client_id": {"app"}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Host = host
		resp := do(r)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	decision := do(consentRequest(http.MethodPost, "http://127.0.0.1"))
	_ = decision.Body.Close()
	location, err := url.Parse(decision.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := location.Query().Get("code")
	for _, host := range []string{"rebound.example", "ovdb.localhost.example", "evillocalhost", ".localhost"} {
		if status := exchange(code, host); status != http.StatusForbidden {
			t.Errorf("page code on Host %q: %d", host, status)
		}
	}
	if status := exchange(code, "ovdb.localhost:6832"); status != http.StatusOK {
		t.Errorf("page code on a loopback Host: %d", status)
	}
	caps, err := auth.ParseCapabilities("records:read")
	if err != nil {
		t.Fatal(err)
	}
	store.PutCode("embedder-code", "app", "http://localhost:1/cb", "dev", caps)
	if status := exchange("embedder-code", "vault.example"); status != http.StatusOK {
		t.Errorf("embedder code on a public Host: %d", status)
	}
}

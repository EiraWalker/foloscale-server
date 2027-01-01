// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/proxyrotator"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/urllib"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

const (
	defaultHTTPClientTimeout = 20 * time.Second
	defaultAcceptHeader      = "application/xml,application/atom+xml,application/rss+xml,application/rdf+xml,application/feed+json,text/html,*/*;q=0.9"
)

var (
	ErrFoloScope          = errors.New("feed request left the configured base URL")
	ErrHostnameResolution = errors.New("fetcher: unable to resolve request hostname")
	ErrPrivateNetworkHost = errors.New("fetcher: refusing to access private network host")
)

type proxySource int

const (
	proxySourceNone proxySource = iota
	proxySourceFeed
	proxySourceApplication
	proxySourceRotator
)

type RequestBuilder struct {
	strictFeed  bool
	directFeed  bool
	proxyFixed  bool
	fixedProxy  *url.URL
	fixedSource proxySource

	foloScope          *rsshub.Scope
	requestContext     context.Context
	resourceContext    context.Context
	headers            http.Header
	cookie             string
	cookieSiteHost     string
	basicAuth          string
	basicAuthSiteHost  string
	clientProxyURL     *url.URL
	clientTimeout      time.Duration
	useClientProxy     bool
	withoutRedirects   bool
	ignoreTLSErrors    bool
	disableHTTP2       bool
	disableCompression bool
	proxyRotator       *proxyrotator.ProxyRotator
	feedProxyURL       string
}

func NewRequestBuilder() *RequestBuilder {
	return &RequestBuilder{
		headers:       make(http.Header),
		clientTimeout: defaultHTTPClientTimeout,
	}
}

// Clone returns an independent copy of the builder. Mutating the copy (for
// example to disable redirects for a single request) leaves the original
// untouched.
func (r *RequestBuilder) Clone() *RequestBuilder {
	clone := *r
	clone.headers = r.headers.Clone()
	return &clone
}

func (r *RequestBuilder) WithHeader(key, value string) *RequestBuilder {
	r.headers.Set(key, value)
	return r
}

func (r *RequestBuilder) WithETag(etag string) *RequestBuilder {
	if etag != "" {
		r.headers.Set("If-None-Match", etag)
	}
	return r
}

func (r *RequestBuilder) WithLastModified(lastModified string) *RequestBuilder {
	if lastModified != "" {
		r.headers.Set("If-Modified-Since", lastModified)
	}
	return r
}

func (r *RequestBuilder) WithUserAgent(userAgent string, defaultUserAgent string) *RequestBuilder {
	if userAgent != "" {
		r.headers.Set("User-Agent", userAgent)
	} else {
		r.headers.Set("User-Agent", defaultUserAgent)
	}
	return r
}

// WithCookie sets the Cookie header for requests to the website of siteURL,
// that is its host or any host sharing its registrable domain. A cookie
// configured for a feed must not be sent to the other websites it links to.
func (r *RequestBuilder) WithCookie(cookie, siteURL string) *RequestBuilder {
	if cookie != "" {
		r.cookie = cookie
		r.cookieSiteHost = ""
		if parsedSiteURL, err := url.Parse(siteURL); err == nil {
			r.cookieSiteHost = parsedSiteURL.Hostname()
		}
	}
	return r
}

// WithUsernameAndPassword sets the Basic authentication header for requests to
// the website of siteURL, with the same rule as WithCookie.
func (r *RequestBuilder) WithUsernameAndPassword(username, password, siteURL string) *RequestBuilder {
	if username != "" && password != "" {
		r.basicAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		r.basicAuthSiteHost = ""
		if parsedSiteURL, err := url.Parse(siteURL); err == nil {
			r.basicAuthSiteHost = parsedSiteURL.Hostname()
		}
	}
	return r
}

// WithFoloScope binds credentials and any private-network exception to one feed base.
func (r *RequestBuilder) WithFoloScope(scope *rsshub.Scope) *RequestBuilder {
	r.foloScope = scope
	return r
}

func (r *RequestBuilder) WithContext(ctx context.Context) *RequestBuilder {
	r.requestContext = ctx
	return r
}

// WithFoloPublicResource applies the direct-dial network guard to a Folo image
// or reader request. Only an explicit, credential-free private scope may make
// an exception. Environment and feed proxies do not handle these requests.
func (r *RequestBuilder) WithFoloPublicResource(ctx context.Context, privateScope *rsshub.Scope) *RequestBuilder {
	r.resourceContext = ctx
	r.foloScope = nil
	if privateScope != nil && privateScope.Private {
		r.foloScope = &rsshub.Scope{Base: privateScope.Base, Private: true}
	}
	return r
}

func (r *RequestBuilder) WithProxyRotator(proxyRotator *proxyrotator.ProxyRotator) *RequestBuilder {
	r.proxyRotator = proxyRotator
	return r
}

func (r *RequestBuilder) WithCustomApplicationProxyURL(proxyURL *url.URL) *RequestBuilder {
	r.clientProxyURL = proxyURL
	return r
}

func (r *RequestBuilder) UseCustomApplicationProxyURL(value bool) *RequestBuilder {
	r.useClientProxy = value
	return r
}

func (r *RequestBuilder) WithCustomFeedProxyURL(proxyURL string) *RequestBuilder {
	r.feedProxyURL = proxyURL
	return r
}

func (r *RequestBuilder) WithTimeout(timeout time.Duration) *RequestBuilder {
	r.clientTimeout = timeout
	return r
}

func (r *RequestBuilder) WithoutRedirects() *RequestBuilder {
	r.withoutRedirects = true
	return r
}

func (r *RequestBuilder) DisableHTTP2(value bool) *RequestBuilder {
	r.disableHTTP2 = value
	return r
}

func (r *RequestBuilder) IgnoreTLSErrors(value bool) *RequestBuilder {
	r.ignoreTLSErrors = value
	return r
}

func (r *RequestBuilder) WithoutCompression() *RequestBuilder {
	r.disableCompression = true
	return r
}

func (r *RequestBuilder) selectedProxy() (*url.URL, proxySource, error) {
	if r.directFeed {
		return nil, proxySourceNone, nil
	}
	if r.proxyFixed {
		return r.fixedProxy, r.fixedSource, nil
	}
	var clientProxyURL *url.URL
	proxySource := proxySourceNone

	switch {
	case r.feedProxyURL != "":
		var err error
		clientProxyURL, err = url.Parse(r.feedProxyURL)
		if err != nil {
			return nil, proxySourceFeed, fmt.Errorf(`fetcher: invalid feed proxy URL %q: %w`, r.feedProxyURL, err)
		}
		proxySource = proxySourceFeed
	case r.useClientProxy && r.clientProxyURL != nil:
		clientProxyURL = r.clientProxyURL
		proxySource = proxySourceApplication
	case r.proxyRotator != nil && r.proxyRotator.HasProxies():
		clientProxyURL = r.proxyRotator.GetNextProxy()
		proxySource = proxySourceRotator
	}

	return clientProxyURL, proxySource, nil
}

func (r *RequestBuilder) ExecuteRequest(requestURL string) (*http.Response, error) {
	clientProxyURL, proxySource, err := r.selectedProxy()
	if err != nil {
		return nil, err
	}
	directDialer := &net.Dialer{
		Timeout:   10 * time.Second, // Default is 30s.
		KeepAlive: 15 * time.Second, // Default is 30s.
	}

	proxyDialer := &net.Dialer{
		Timeout:   10 * time.Second, // Default is 30s.
		KeepAlive: 15 * time.Second, // Default is 30s.
	}

	// The environment proxy is resolved with httpproxy rather than
	// http.ProxyFromEnvironment, which caches the environment on first use.
	routingTransport := &proxyRoutingTransport{
		selectProxy:    httpproxy.FromEnvironment().ProxyFunc(),
		trustProxy:     true,
		foloScope:      r.foloScope,
		pinProxyTarget: r.strictFeed,
		foloPublic:     r.resourceContext != nil,
	}

	if r.directFeed {
		routingTransport.selectProxy = func(*url.URL) (*url.URL, error) { return nil, nil }
	}
	if clientProxyURL != nil {
		allowPrivateFeedProxy := config.Opts != nil && config.Opts.FetcherAllowPrivateFeedProxy()
		routingTransport.selectProxy = func(*url.URL) (*url.URL, error) { return clientProxyURL, nil }
		routingTransport.trustProxy = proxySource != proxySourceFeed || allowPrivateFeedProxy
	}
	if r.resourceContext != nil {
		routingTransport.selectProxy = func(*url.URL) (*url.URL, error) { return nil, nil }
	}

	// Perform the private-network check inside the dialer's Control callback,
	// which fires after DNS resolution but before the TCP connection is made.
	// This eliminates TOCTOU / DNS-rebinding vulnerabilities: the resolved IP
	// that is checked is exactly the IP that will be connected to.
	allowPrivateNetworks := r.resourceContext == nil && (config.Opts == nil || config.Opts.FetcherAllowPrivateNetworks())
	if !allowPrivateNetworks {
		directDialer.Control = func(network, address string, c syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}

			ip := net.ParseIP(host)
			if urllib.IsNonPublicIP(ip) {
				return fmt.Errorf("%w %q", ErrPrivateNetworkHost, host)
			}

			return nil
		}
	}

	scopedDialer := *directDialer
	if r.foloScope != nil && r.foloScope.Private {
		scopedDialer.Control = func(network, address string, conn syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return err
			}
			ip = ip.Unmap()
			if ip.IsPrivate() || ip.IsLoopback() {
				return nil
			}
			if urllib.IsNonPublicIP(net.ParseIP(host)) {
				return ErrPrivateNetworkHost
			}
			return nil
		}
	}

	transport := &http.Transport{
		// A request without a route is sent directly, through the guarded dialer.
		Proxy: func(req *http.Request) (*url.URL, error) {
			route, _ := req.Context().Value(proxyRouteContextKey{}).(proxyRoute)
			return route.proxyURL, route.err
		},
		// Setting `DialContext` disables HTTP/2, this option forces the transport to try HTTP/2 regardless.
		ForceAttemptHTTP2: true,
		MaxIdleConns:      50,               // Default is 100.
		IdleConnTimeout:   10 * time.Second, // Default is 90s.
	}

	transport.DialContext = directDialer.DialContext
	if !allowPrivateNetworks {
		// The proxy selected for a request is a trusted hop for that request only.
		// A direct request, including a redirect to the proxy's own address, is
		// always checked.
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			route, _ := ctx.Value(proxyRouteContextKey{}).(proxyRoute)
			if route.trustedDialAddress != "" && route.trustedDialAddress == normalizeDialAddress(addr) {
				return proxyDialer.DialContext(ctx, network, addr)
			}

			if route.foloPrivateDial {
				return scopedDialer.DialContext(ctx, network, addr)
			}
			return directDialer.DialContext(ctx, network, addr)
		}
	}

	if r.ignoreTLSErrors {
		//  Add insecure ciphers if we are ignoring TLS errors. This allows to connect to badly configured servers anyway
		ciphers := slices.Concat(tls.CipherSuites(), tls.InsecureCipherSuites())
		cipherSuites := make([]uint16, 0, len(ciphers))
		for _, cipher := range ciphers {
			cipherSuites = append(cipherSuites, cipher.ID)
		}
		transport.TLSClientConfig = &tls.Config{
			CipherSuites:       cipherSuites,
			InsecureSkipVerify: true,
		}
	}

	if r.disableHTTP2 {
		transport.ForceAttemptHTTP2 = false

		// https://pkg.go.dev/net/http#hdr-HTTP_2
		// Programs that must disable HTTP/2 can do so by setting [Transport.TLSNextProto] (for clients) or [Server.TLSNextProto] (for servers) to a non-nil, empty map.
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}

	var clientProxyURLRedacted string
	if clientProxyURL != nil {
		clientProxyURLRedacted = clientProxyURL.Redacted()
	}

	client := &http.Client{
		Timeout: r.clientTimeout,
	}

	if r.strictFeed {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			start := via[0].URL
			if start.Host != req.URL.Host || start.Scheme != req.URL.Scheme {
				req.Header.Del("Cookie")
				req.Header.Del("Authorization")
				req.Header.Del("Referer")
				if start.RawQuery != "" || start.User != nil {
					return ErrFoloScope
				}
			}
			if req.URL.User != nil {
				return ErrFoloScope
			}
			return nil
		}
	}
	if r.withoutRedirects {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	if r.resourceContext != nil && !r.withoutRedirects {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("fetcher: too many resource redirects")
			}
			if req.URL.Hostname() != via[0].URL.Hostname() || r.headers.Get("Referer") == "" {
				req.Header.Del("Referer")
			} else {
				req.Header.Set("Referer", r.headers.Get("Referer"))
			}
			return nil
		}
	}

	routingTransport.transport = transport
	client.Transport = routingTransport

	ctx := context.Background()
	if r.requestContext != nil {
		ctx = r.requestContext
	}
	if r.resourceContext != nil {
		ctx = r.resourceContext
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}

	req.Header = r.headers.Clone()
	if r.cookie != "" && isSameSite(req.URL.Hostname(), r.cookieSiteHost) {
		req.Header.Set("Cookie", r.cookie)
	}
	if r.basicAuth != "" && isSameSite(req.URL.Hostname(), r.basicAuthSiteHost) {
		req.Header.Set("Authorization", r.basicAuth)
	}

	if r.disableCompression {
		req.Header.Set("Accept-Encoding", "identity")
	} else {
		req.Header.Set("Accept-Encoding", "br,gzip")
	}

	// Set default Accept header if not already set.
	// Note that for the media proxy requests, we need to forward the browser Accept header.
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", defaultAcceptHeader)
	}

	req.Header.Set("Connection", "close")

	if !r.strictFeed {
		slog.Debug("Making outgoing request", slog.Group("request",
			slog.String("method", req.Method),
			slog.String("url", urllib.RedactedURL(req.URL.String())),
			slog.Any("headers", redactedHeaders(req.Header)),
			slog.Bool("without_redirects", r.withoutRedirects),
			slog.Bool("use_app_client_proxy", r.useClientProxy),
			slog.String("client_proxy_url", clientProxyURLRedacted),
			slog.Bool("ignore_tls_errors", r.ignoreTLSErrors),
			slog.Bool("disable_http2", r.disableHTTP2),
		))

	}

	response, err := client.Do(req)
	return response, urllib.RedactURLInError(err)
}

// redactedHeaders returns a copy of headers with the credential values replaced, for logging.
func redactedHeaders(headers http.Header) http.Header {
	redacted := headers.Clone()
	for _, headerName := range []string{"Authorization", "Cookie", "Proxy-Authorization", "X-Goog-Api-Key"} {
		if redacted.Get(headerName) != "" {
			redacted.Set(headerName, "<redacted>")
		}
	}
	return redacted
}

// FeedURLAfterRedirect returns the URL to store for a feed requested at
// requestedURL and served by effectiveURL. Credentials are bound to the website
// of the stored URL, so they must not follow a redirect to another website.
func (r *RequestBuilder) FeedURLAfterRedirect(requestedURL, effectiveURL string) string {
	hasCredentials := r.cookie != "" || r.basicAuth != ""
	if hasCredentials && !IsSameSiteURL(effectiveURL, requestedURL) {
		return requestedURL
	}
	return effectiveURL
}

// IsSameSiteURL reports whether the hosts of both URLs are on the same website.
func IsSameSiteURL(rawURL, siteURL string) bool {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return false
	}

	parsedSiteURL, err := url.Parse(siteURL)
	if err != nil {
		return false
	}

	return isSameSite(parsedURL.Hostname(), parsedSiteURL.Hostname())
}

// isSameSite reports whether host and siteHost are the same host, or share the
// same registrable domain, like "www.example.org" and "feeds.example.org".
// Hosts under a public suffix, like "alice.github.io" and "bob.github.io", are
// different websites.
func isSameSite(host, siteHost string) bool {
	if host == "" || siteHost == "" {
		return false
	}

	if host == siteHost {
		return true
	}

	domain, err := registrableDomain(host)
	if err != nil {
		return false
	}

	siteDomain, err := registrableDomain(siteHost)
	if err != nil {
		return false
	}

	return domain == siteDomain
}

// registrableDomain returns the eTLD+1 of host. The public suffix list only
// matches lowercase ASCII names, so the host is converted to that form first.
// IP addresses and single-label hosts don't have one.
func registrableDomain(host string) (string, error) {
	asciiHost, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", err
	}

	return publicsuffix.EffectiveTLDPlusOne(asciiHost)
}

func normalizeDialAddress(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}

	return net.JoinHostPort(strings.ToLower(host), port)
}

func normalizeProxyDialAddress(proxyURL *url.URL) string {
	if proxyURL == nil {
		return ""
	}

	port := proxyURL.Port()
	if port == "" {
		switch strings.ToLower(proxyURL.Scheme) {
		case "", "http":
			port = "80"
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			return ""
		}
	}

	return net.JoinHostPort(strings.ToLower(proxyURL.Hostname()), port)
}

type proxyRouteContextKey struct{}

// proxyRoute is the proxy selected for a single request of a redirect chain.
type proxyRoute struct {
	foloPrivateDial    bool
	proxyURL           *url.URL
	trustedDialAddress string
	err                error
}

// proxyRoutingTransport selects the proxy of each request and records it in the request context.
type proxyRoutingTransport struct {
	foloScope      *rsshub.Scope
	foloPublic     bool
	transport      *http.Transport
	selectProxy    func(*url.URL) (*url.URL, error)
	trustProxy     bool
	pinProxyTarget bool
}

func (t *proxyRoutingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.foloPublic {
		target, err := rsshub.HTTPURL(req.URL.String())
		if err != nil || target.Port() != "" && t.foloScope == nil {
			return nil, ErrFoloScope
		}
	}
	if t.foloScope != nil && !rsshub.Within(req.URL, t.foloScope.Base) {
		return nil, ErrFoloScope
	}
	proxyURL, err := t.selectProxy(req.URL)
	route := proxyRoute{proxyURL: proxyURL, err: err,
		foloPrivateDial: proxyURL == nil && t.foloScope != nil && t.foloScope.Private}
	if err == nil && t.trustProxy {
		route.trustedDialAddress = normalizeProxyDialAddress(proxyURL)
	}

	request := req.WithContext(context.WithValue(req.Context(), proxyRouteContextKey{}, route))
	if t.foloScope != nil && t.foloScope.Key != "" {
		target := *request.URL
		query := target.Query()
		query.Set("key", t.foloScope.Key)
		target.RawQuery = query.Encode()
		request.URL = &target
	}
	transport := t.transport
	if t.pinProxyTarget && proxyURL != nil && err == nil {
		// Resolve once locally and give the proxy the checked address, including
		// for CONNECT. Keep the original Host and TLS server name.
		if req.URL.Scheme != "https" && (request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" || request.URL.RawQuery != "") {
			return nil, ErrFoloScope
		}
		ips, err := net.DefaultResolver.LookupNetIP(req.Context(), "ip", req.URL.Hostname())
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, ErrHostnameResolution
		}
		for _, ip := range ips {
			if urllib.IsNonPublicIP(net.IP(ip.AsSlice())) {
				return nil, ErrPrivateNetworkHost
			}
		}
		dst := *request.URL
		port := dst.Port()
		if port == "" {
			port = "80"
			if dst.Scheme == "https" {
				port = "443"
			}
		}
		dst.Host = net.JoinHostPort(ips[0].String(), port)
		request.URL = &dst
		request.Host = req.URL.Host
		transport = t.transport.Clone()
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		transport.TLSClientConfig.ServerName = req.URL.Hostname()
		if proxyURL.Scheme == "https" {
			proxyTLS := &tls.Config{ServerName: proxyURL.Hostname()}
			transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := transport.DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				wrapped := tls.Client(conn, proxyTLS)
				if err = wrapped.HandshakeContext(ctx); err != nil {
					conn.Close()
					return nil, err
				}
				return wrapped, nil
			}
		}
		defer transport.CloseIdleConnections()
	}
	response, err := transport.RoundTrip(request)
	if response != nil && (t.foloScope != nil || t.pinProxyTarget) {
		// The access key belongs to this request only, never to the persisted feed URL.
		response.Request = req
	}
	return response, err
}

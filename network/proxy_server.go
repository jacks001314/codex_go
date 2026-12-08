package network

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/elazarl/goproxy"
	vhost "github.com/inconshreveable/go-vhost"
	socks5 "github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/statute"
	"golang.org/x/net/http2"
	"inet.af/tcpproxy"
)

type ProxyServer struct {
	ctx           context.Context
	httpListener  net.Listener
	socksListener net.Listener
	httpServer    *http.Server
	httpProxy     *goproxy.ProxyHttpServer
	mitm          *proxyMITMRuntime
	policy        atomic.Pointer[proxyRuntimePolicy]
	policyDecider ProxyPolicyDecider
	blocked       ProxyBlockedRequestObserver
	blockedMu     sync.Mutex
	blockedEvents []ProxyBlockedRequest
	blockedTotal  uint64
	auditSink     ProxyPolicyAuditSink
	auditMetadata ProxyAuditMetadata
	auditProvider ProxyAuditMetadataProvider
	environmentID string
	cancel        context.CancelFunc
	wait          sync.WaitGroup
	closeOnce     sync.Once
	tracker       proxyConnTracker
	// proxyPrivateIPsViaUpstream selects routing for permitted private IP
	// destinations without changing destination policy. It belongs to this
	// proxy launch and is set by the execution host (Rust #48568
	// NetworkProxyState::proxy_private_ips_via_upstream); the wire policy
	// cannot override it.
	proxyPrivateIPsViaUpstream atomic.Bool
	// tcpUpstreamProxy is the executor-provisioned mandatory HTTP CONNECT next
	// hop for opaque SOCKS TCP (Rust #61372 NetworkProxyState::tcp_upstream_proxy).
	// The wire policy cannot set or clear it.
	tcpUpstreamProxy atomic.Pointer[TcpUpstreamProxy]
	// serveErr records the first listener failure so Wait can fail fast
	// (Rust NetworkProxyHandle::wait).
	serveErrMu sync.Mutex
	serveErr   error
	// baseEnv is the process environment this proxy was started with; it names
	// the HTTP CONNECT next hop for upstream-routed TCP traffic (Rust #60523).
	baseEnv map[string]string
}

// localAWSSigners lists the signing pairs whose placeholders a local process may
// use. Credential masking is only meaningful when brokerage and MITM are on.
func (p *proxyRuntimePolicy) localAWSSigners() []*AWSSigV4Signer {
	if p == nil || !p.settings.Enabled || !p.settings.CredentialBroker || !p.settings.MITM {
		return nil
	}
	var signers []*AWSSigV4Signer
	for _, hooks := range p.mitmHooks {
		for _, hook := range hooks {
			if hook.Actions.AWSSigV4 != nil {
				signers = append(signers, hook.Actions.AWSSigV4)
			}
		}
	}
	return signers
}

func maskLocalAWSCredentials(policy *proxyRuntimePolicy, env map[string]string, mitm *proxyMITMRuntime) {
	signers := policy.localAWSSigners()
	if len(signers) == 0 {
		return
	}
	caPath := ""
	if mitm != nil {
		caPath = mitm.trustBundlePath
	}
	MaskLocalAWSEnv(signers, env, caPath)
}

type proxyRuntimePolicy struct {
	settings         ProxySettings
	allowMatcher     *ProxyDomainMatcher
	denyMatcher      *ProxyDomainMatcher
	reviewMatcher    *ProxyDomainMatcher
	mitmHooks        ProxyMITMHooksByHost
	broker           *ProxyCredentialBroker
	headerInjections []ProxyHeaderInjection
	// constraints is the controller-side managed policy (Rust #62882).
	constraints ProxyConstraints
	// standalone marks the codex-network-proxy process.
	standalone bool
}

func StartProxyManagedNetwork(ctx context.Context, config ProxyConfig, baseEnv map[string]string) (*PreparedProxyManagedNetwork, error) {
	return startProxyManagedNetworkWithClient(ctx, config, baseEnv, true)
}

// startProxyManagedNetworkWithClient builds the managed network environment for
// a local sandboxed process. Remote environments keep the caller's AWS
// credentials: only a local process receives the placeholder pair (#56554).
func startProxyManagedNetworkWithClient(ctx context.Context, config ProxyConfig, baseEnv map[string]string, maskLocalAWS bool) (*PreparedProxyManagedNetwork, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runtimeConfig, err := ResolveProxyRuntime(config)
	if err != nil {
		return nil, err
	}
	server, err := startProxyServer(ctx, config, runtimeConfig, baseEnv)
	if err != nil {
		return nil, err
	}
	httpAddr := *server.httpListener.Addr().(*net.TCPAddr)
	socksAddr := httpAddr
	if server.socksListener != nil {
		socksAddr = *server.socksListener.Addr().(*net.TCPAddr)
	}
	prepared := PrepareProxyManagedNetwork(baseEnv, httpAddr, socksAddr, server.socksListener != nil, config.Network)
	server.mitm.ApplyChildEnv(prepared.Env)
	server.runtimePolicy().broker.SetDestinationHints(baseEnv)
	server.runtimePolicy().broker.VirtualizeChildEnv(prepared.Env)
	if maskLocalAWS {
		maskLocalAWSCredentials(server.runtimePolicy(), prepared.Env, server.mitm)
	}
	prepared.server = server
	prepared.baseEnv = cloneProxyEnv(baseEnv)
	prepared.config = config
	prepared.httpAddr = httpAddr
	prepared.socksAddr = socksAddr
	prepared.socksEnabled = server.socksListener != nil
	prepared.environments = map[string]*PreparedProxyManagedNetwork{}
	return &prepared, nil
}

func cloneProxyEnv(values map[string]string) map[string]string {
	cloned := make(map[string]string, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func startProxyServer(parent context.Context, config ProxyConfig, runtimeConfig ProxyRuntimeConfig, baseEnv map[string]string) (*ProxyServer, error) {
	settings := config.Network
	ctx, cancel := context.WithCancel(parent)
	policy, err := buildProxyRuntimePolicy(settings, config.CredentialBroker)
	if err != nil {
		cancel()
		return nil, err
	}
	policy.headerInjections = cloneProxyHeaderInjections(config.HeaderInjections)
	policy.constraints = cloneProxyConstraints(config.Constraints)
	policy.standalone = config.Standalone
	var mitmRuntime *proxyMITMRuntime
	if settings.MITM {
		mitmRuntime, err = newProxyMITMRuntime(baseEnv, settings.MITMCA)
		if err != nil {
			cancel()
			return nil, err
		}
	}
	httpListener, err := listenProxyTCP(runtimeConfig.HTTPAddr, proxyWindowsHTTPPortRange())
	if err != nil {
		if mitmRuntime != nil {
			mitmRuntime.Close()
		}
		cancel()
		return nil, fmt.Errorf("start HTTP network proxy: %w", err)
	}
	server := &ProxyServer{
		ctx:           ctx,
		httpListener:  httpListener,
		cancel:        cancel,
		mitm:          mitmRuntime,
		policyDecider: config.PolicyDecider,
		blocked:       config.BlockedObserver,
		auditSink:     config.AuditSink,
		auditMetadata: config.AuditMetadata,
		auditProvider: config.AuditMetadataProvider,
		environmentID: config.EnvironmentID,
		baseEnv:       cloneProxyEnv(baseEnv),
	}
	server.policy.Store(policy)
	server.SetProxyPrivateIPsViaUpstream(config.PrivateIPsViaUpstream)
	server.SetTcpUpstreamProxy(config.TcpUpstreamProxy)
	server.httpProxy, err = server.newHTTPProxy(baseEnv)
	if err != nil {
		_ = httpListener.Close()
		if mitmRuntime != nil {
			mitmRuntime.Close()
		}
		cancel()
		return nil, err
	}
	server.httpServer = &http.Server{
		Handler:           http.HandlerFunc(server.serveHTTPProxy),
		ReadHeaderTimeout: 30 * time.Second,
		ConnContext:       proxyHTTPConnContext,
	}
	if settings.EnableSocks5 {
		socksListener, listenErr := listenProxyTCP(runtimeConfig.SocksAddr, proxyWindowsSOCKSPortRange())
		if listenErr != nil {
			_ = httpListener.Close()
			if mitmRuntime != nil {
				mitmRuntime.Close()
			}
			cancel()
			return nil, fmt.Errorf("start SOCKS5 network proxy: %w", listenErr)
		}
		server.socksListener = &proxyTrackingListener{Listener: socksListener, tracker: &server.tracker}
	}
	server.wait.Add(1)
	go func() {
		defer server.wait.Done()
		if err := server.httpServer.Serve(proxyHTTPValidationListener{Listener: server.httpListener, tracker: &server.tracker}); err != nil && !errors.Is(err, http.ErrServerClosed) {
			server.reportServeError(errors.New("http proxy listener failed"))
		}
	}()
	if server.socksListener != nil {
		server.wait.Add(1)
		go func() {
			defer server.wait.Done()
			if err := server.serveSOCKS5(); err != nil && !errors.Is(err, net.ErrClosed) {
				server.reportServeError(errors.New("socks proxy listener failed"))
			}
		}()
	}
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	return server, nil
}

// StartStandaloneProxy runs the network policy proxy without a Codex
// permissions profile, binding the configured addresses directly (Rust
// codex-network-proxy #46573).
func StartStandaloneProxy(ctx context.Context, config ProxyConfig, baseEnv map[string]string) (*ProxyServer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// The standalone process may narrow a managed wildcard to an explicit local
	// grant (Rust #62882).
	config.Standalone = true
	runtimeConfig, err := ResolveProxyRuntime(config)
	if err != nil {
		return nil, err
	}
	return startProxyServer(ctx, config, runtimeConfig, baseEnv)
}

// reportServeError records the first terminal listener failure and cancels the
// server so the other listener stops and Wait can return.
func (s *ProxyServer) reportServeError(err error) {
	if s == nil || err == nil {
		return
	}
	s.serveErrMu.Lock()
	if s.serveErr == nil {
		s.serveErr = err
	}
	s.serveErrMu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

// Wait blocks until every proxy listener stops and reports the first listener
// failure (Rust NetworkProxyHandle::wait).
func (s *ProxyServer) Wait() error {
	if s == nil {
		return nil
	}
	s.wait.Wait()
	s.serveErrMu.Lock()
	defer s.serveErrMu.Unlock()
	return s.serveErr
}

func (s *ProxyServer) runtimePolicy() *proxyRuntimePolicy {
	if s == nil {
		return &proxyRuntimePolicy{broker: NewProxyCredentialBroker(false)}
	}
	if policy := s.policy.Load(); policy != nil {
		return policy
	}
	return &proxyRuntimePolicy{broker: NewProxyCredentialBroker(false)}
}

// validateProxyConfigUpdate mirrors Rust NetworkProxy::validate_config_update
// (#60046): an in-place reload may change policy, but every setting that
// decides which listeners the process already bound must stay put.
func validateProxyConfigUpdate(current ProxySettings, next ProxySettings) error {
	if next.Enabled != current.Enabled {
		return fmt.Errorf("cannot update network.enabled on a running proxy")
	}
	if next.ProxyURL != current.ProxyURL {
		return fmt.Errorf("cannot update network.proxy_url on a running proxy")
	}
	if next.SocksURL != current.SocksURL {
		return fmt.Errorf("cannot update network.socks_url on a running proxy")
	}
	if next.EnableSocks5 != current.EnableSocks5 {
		return fmt.Errorf("cannot update network.enable_socks5 on a running proxy")
	}
	if next.EnableSocks5UDP != current.EnableSocks5UDP {
		return fmt.Errorf("cannot update network.enable_socks5_udp on a running proxy")
	}
	return nil
}

func (s *ProxyServer) ReloadConfig(config ProxyConfig) error {
	if s == nil {
		return fmt.Errorf("network proxy is unavailable")
	}
	if _, err := ResolveProxyRuntime(config); err != nil {
		return err
	}
	settings := config.Network
	if err := validateProxyConfigUpdate(s.runtimePolicy().settings, settings); err != nil {
		return err
	}
	if settings.EnableSocks5 != (s.socksListener != nil) {
		return fmt.Errorf("changing enable_socks5 requires restarting the network proxy")
	}
	if settings.MITM && s.mitm == nil {
		return fmt.Errorf("enabling MITM requires restarting the network proxy")
	}
	policy, err := buildProxyRuntimePolicy(settings, s.runtimePolicy().broker)
	if err != nil {
		return err
	}
	policy.constraints = cloneProxyConstraints(s.runtimePolicy().constraints)
	policy.standalone = s.runtimePolicy().standalone
	s.policy.Store(policy)
	return nil
}

func buildProxyRuntimePolicy(settings ProxySettings, broker *ProxyCredentialBroker) (*proxyRuntimePolicy, error) {
	hooks, err := CompileProxyMITMHooks(ProxyConfig{Network: settings})
	if err != nil {
		return nil, err
	}
	allowMatcher, err := CompileProxyDomainMatcher(settings.AllowedDomains(), false)
	if err != nil {
		return nil, fmt.Errorf("compile network.allowed_domains: %w", err)
	}
	denyMatcher, err := CompileProxyDomainMatcher(settings.DeniedDomains(), true)
	if err != nil {
		return nil, fmt.Errorf("compile network.denied_domains: %w", err)
	}
	reviewMatcher, err := CompileProxyDomainMatcher(settings.ReviewDomains, false)
	if err != nil {
		return nil, fmt.Errorf("compile network.review_domains: %w", err)
	}
	// A disabled proxy must not activate brokerage even when the settings
	// still carry credential_broker = true (Rust
	// core/src/config/network_proxy_spec.rs:381-390).
	if broker == nil || !CredentialBrokerEnabledForSettings(settings) {
		broker = NewProxyCredentialBrokerWithOpenAIHost(
			CredentialBrokerEnabledForSettings(settings),
			ConfiguredCredentialProviders(settings.CredentialProviders),
			settings.CredentialBrokerOpenAIHost,
		)
	}
	return &proxyRuntimePolicy{
		settings:      settings,
		allowMatcher:  allowMatcher,
		denyMatcher:   denyMatcher,
		reviewMatcher: reviewMatcher,
		mitmHooks:     hooks,
		broker:        broker,
	}, nil
}

func (s *ProxyServer) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if s.httpServer != nil {
			if err := s.httpServer.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				closeErr = err
			}
		}
		if s.socksListener != nil {
			if err := s.socksListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) && closeErr == nil {
				closeErr = err
			}
		}
		// Hijacked CONNECT tunnels and SOCKS5 connections are not owned by the
		// HTTP server; close them so teardown does not leave tunnels alive
		// (Rust #43884).
		s.tracker.closeAll()
		s.wait.Wait()
		if s.mitm != nil {
			s.mitm.Close()
		}
	})
	return closeErr
}

func (s *ProxyServer) BlockedSnapshot() []ProxyBlockedRequest {
	if s == nil {
		return nil
	}
	s.blockedMu.Lock()
	defer s.blockedMu.Unlock()
	return append([]ProxyBlockedRequest(nil), s.blockedEvents...)
}

func (s *ProxyServer) DrainBlocked() []ProxyBlockedRequest {
	if s == nil {
		return nil
	}
	s.blockedMu.Lock()
	defer s.blockedMu.Unlock()
	out := append([]ProxyBlockedRequest(nil), s.blockedEvents...)
	s.blockedEvents = nil
	return out
}

func (s *ProxyServer) BlockedTotal() uint64 {
	if s == nil {
		return 0
	}
	s.blockedMu.Lock()
	defer s.blockedMu.Unlock()
	return s.blockedTotal
}

func (s *ProxyServer) serveHTTPProxy(w http.ResponseWriter, request *http.Request) {
	if err := proxyRawRequestValidationError(request.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := validateAbsoluteFormHostHeader(request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if socketPath := request.Header.Get("X-Unix-Socket"); socketPath != "" {
		s.serveHTTPUnixSocket(w, request, socketPath)
		return
	}
	host, port, err := proxyRequestDestination(request)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	protocol := ProxyProtocolHTTP
	if request.Method == http.MethodConnect {
		protocol = ProxyProtocolHTTPSConnect
	}
	if reason := s.blockReasonFor(request.Context(), request.Method, protocol, host, port, request.RemoteAddr); reason != "" {
		writeProxyBlockedResponse(w, reason)
		return
	}
	if request.Method == http.MethodConnect {
		if reason := s.connectBlockReason(host, port); reason != "" {
			writeProxyBlockedResponse(w, reason)
			return
		}
	} else {
		request = request.WithContext(context.WithValue(request.Context(), proxyHTTPPolicyContextKey{}, proxyHTTPPolicyContext{host: host, port: port}))
		// The raw-host validation state belongs to the first request on this connection.
		// Closing plain HTTP connections prevents a later request from bypassing that check.
		request.Close = true
	}
	s.httpProxy.ServeHTTP(w, request)
}

func (s *ProxyServer) serveHTTPUnixSocket(w http.ResponseWriter, request *http.Request, socketPath string) {
	policy := s.runtimePolicy()
	if !utf8.ValidString(socketPath) {
		http.Error(w, "invalid x-unix-socket header", http.StatusBadRequest)
		return
	}
	if !policy.settings.Enabled {
		writeProxyBlockedResponse(w, ProxyReasonProxyDisabled)
		return
	}
	if !(&policy.settings.Mode).AllowsMethod(request.Method) {
		writeProxyBlockedResponse(w, ProxyReasonMethodNotAllowed)
		return
	}
	if !proxyUnixSocketSupported() {
		http.Error(w, "unix sockets unsupported", http.StatusNotImplemented)
		return
	}
	allowed := boolPointerValue(policy.settings.DangerouslyAllowAllUnixSockets)
	if !allowed {
		for _, path := range policy.settings.AllowUnixSockets() {
			if path == socketPath {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		writeProxyBlockedResponse(w, ProxyReasonNotAllowed)
		return
	}
	outbound := request.Clone(request.Context())
	outbound.RequestURI = ""
	outbound.URL.Scheme = "http"
	if outbound.URL.Host == "" {
		outbound.URL.Host = "unix-socket"
	}
	outbound.Header.Del("X-Unix-Socket")
	removeProxyHopByHopRequestHeaders(outbound.Header)
	response, err := proxyUnixSocketRoundTrip(outbound, socketPath)
	if err != nil {
		http.Error(w, "unix socket proxy failed", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	for key, values := range response.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

func (s *ProxyServer) newHTTPProxy(baseEnv map[string]string) (*goproxy.ProxyHttpServer, error) {
	rootCAs, err := proxyUpstreamRootCAs(baseEnv)
	if err != nil {
		return nil, err
	}
	proxy := goproxy.NewProxyHttpServer()
	upstreamProxy := proxyUpstreamFunc(true, baseEnv)
	transport := &http.Transport{
		Proxy: func(request *http.Request) (*url.URL, error) {
			if !s.runtimePolicy().settings.AllowUpstreamProxy || !s.requestMayUseUpstreamProxy(request) {
				return nil, nil
			}
			return upstreamProxy(request)
		},
		DialContext:         s.dialCheckedTarget,
		ForceAttemptHTTP2:   true,
		TLSClientConfig:     &tls.Config{RootCAs: rootCAs, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 30 * time.Second,
	}
	// Rust #61860: an MITM'd HTTPS request carries the attribution on the outer
	// CONNECT the transport opens toward the upstream proxy.
	transport.GetProxyConnectHeader = s.upstreamProxyConnectHeader
	proxy.Tr = transport
	var upstreamConnectDial func(network, address string) (net.Conn, error)
	if upstream := ProxyAddressForConnect(baseEnv); upstream != nil {
		upstreamConnectDial = proxy.NewConnectDialToProxy(upstream.Raw)
	}
	proxy.ConnectDialWithReq = func(request *http.Request, networkName, address string) (net.Conn, error) {
		if s.runtimePolicy().settings.AllowUpstreamProxy && s.mayUseUpstreamProxyForAddress(address) {
			if upstream := ProxyAddressForConnect(baseEnv); upstream != nil {
				// Rust #61860: the tunnel's CONNECT carries the attribution only
				// when the selected upstream is the designated endpoint.
				if value := s.toolCallAttribution().headerValueFor(upstream); value != "" {
					dial := proxy.NewConnectDialToProxyWithHandler(upstream.Raw, func(connectReq *http.Request) {
						connectReq.Header.Set(ToolCallAttributionHeader, value)
					})
					if dial != nil {
						return dial(networkName, address)
					}
				}
				if upstreamConnectDial != nil {
					return upstreamConnectDial(networkName, address)
				}
			}
		}
		return s.dialCheckedTarget(request.Context(), networkName, address)
	}
	proxy.OnRequest().HandleConnectFunc(s.handleHTTPConnect)
	proxy.OnRequest().DoFunc(s.handleHTTPRequest)
	return proxy, nil
}

func proxyRequestTargetsNonPublic(request *http.Request) bool {
	if request == nil || request.URL == nil {
		return false
	}
	return proxyAddressTargetsNonPublic(request.URL.Host)
}

// proxyTargetAddressIsNonPublic classifies one request target address and also
// returns its IP literal (nil for hostnames), so the upstream-routing decision
// can reuse the same parse (Rust is_non_public_target).
func proxyTargetAddressIsNonPublic(address string) (bool, net.IP) {
	host := address
	if parsed, _, err := net.SplitHostPort(address); err == nil {
		host = parsed
	}
	normalized := NormalizeProxyHost(host)
	parsed, _ := ParseProxyHost(normalized)
	ip := proxyIPLiteral(normalized)
	return IsLoopbackProxyHost(parsed) || IsNonPublicProxyIP(ip), ip
}

func proxyAddressTargetsNonPublic(address string) bool {
	nonPublic, _ := proxyTargetAddressIsNonPublic(address)
	return nonPublic
}

// SetProxyPrivateIPsViaUpstream selects routing for permitted private IPs
// without changing destination policy (Rust #48568
// NetworkProxyState::set_proxy_private_ips_via_upstream). It is set by the
// execution host at startup, independently of reloadable or remote policy.
func (s *ProxyServer) SetProxyPrivateIPsViaUpstream(enabled bool) {
	if s == nil {
		return
	}
	s.proxyPrivateIPsViaUpstream.Store(enabled)
}

func (s *ProxyServer) proxyPrivateIPsViaUpstreamEnabled() bool {
	if s == nil {
		return false
	}
	return s.proxyPrivateIPsViaUpstream.Load()
}

// SetTcpUpstreamProxy records the executor-provisioned mandatory HTTP CONNECT
// next hop for opaque SOCKS TCP (Rust #61372
// NetworkProxyState::set_tcp_upstream_proxy). It never changes destination
// policy, and the wire policy cannot set or clear it.
func (s *ProxyServer) SetTcpUpstreamProxy(proxy *TcpUpstreamProxy) {
	if s == nil {
		return
	}
	s.tcpUpstreamProxy.Store(normalizeTcpUpstreamProxy(proxy))
}

func (s *ProxyServer) tcpUpstreamProxyValue() *TcpUpstreamProxy {
	if s == nil {
		return nil
	}
	return s.tcpUpstreamProxy.Load()
}

// requestMayUseUpstreamProxy is the managed-network half of the upstream proxy
// decision for one HTTP request (Rust #48568 upstream.rs
// ProxyConfig::proxy_for_target). A nil request keeps the upstream proxy
// eligible, matching the previous behaviour.
func (s *ProxyServer) requestMayUseUpstreamProxy(request *http.Request) bool {
	if request == nil || request.URL == nil {
		return true
	}
	return s.mayUseUpstreamProxyForAddress(request.URL.Host)
}

// mayUseUpstreamProxyForAddress reports whether a request target may be routed
// through a configured upstream proxy: every public target, plus — with the
// executor's opt-in (#48568) — permitted private unicast targets. Loopback,
// link-local, and other special-use targets always connect directly, and
// destination policy still applies before any routing happens.
func (s *ProxyServer) mayUseUpstreamProxyForAddress(address string) bool {
	nonPublic, ip := proxyTargetAddressIsNonPublic(address)
	if !nonPublic {
		return true
	}
	return s.proxyPrivateIPsViaUpstreamEnabled() && IsPrivateNetworkProxyIP(ip)
}

func proxyUpstreamRootCAs(env map[string]string) (*x509.CertPool, error) {
	// Rust #54056 (http-client/src/native_roots.rs): the startup bundles are
	// layered onto a clone of the platform anchors, so one proxy server build
	// cannot mutate the process-wide pool or another build's trust.
	pool := PlatformRootPoolClone()
	paths := map[string]bool{}
	for _, path := range ProxyStartupCAFileEnvValues(env) {
		paths[path] = true
	}
	if value := env[ProxySSLCertDirEnvKey]; value != "" {
		for _, directory := range filepath.SplitList(value) {
			entries, readErr := os.ReadDir(directory)
			if readErr != nil {
				continue
			}
			for _, entry := range entries {
				if !entry.IsDir() {
					paths[filepath.Join(directory, entry.Name())] = true
				}
			}
		}
	}
	for path := range paths {
		contents, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, fmt.Errorf("read startup CA bundle %s: %w", path, readErr)
		}
		if !AppendCertsFromPEMNormalized(pool, contents) {
			return nil, fmt.Errorf("startup CA bundle %s did not contain a certificate", path)
		}
	}
	return pool, nil
}

// AppendCertsFromPEMNormalized adds every parseable certificate block from a
// PEM bundle to the pool, mirroring Rust's NormalizedPem (http-client
// custom_ca.rs): OpenSSL TRUSTED CERTIFICATE sections carry trailing X509_AUX
// trust metadata after the certificate DER, which the standard library's
// AppendCertsFromPEM rejects. The AUX trailing data is trimmed via the
// certificate's ASN.1 length before parsing.
func AppendCertsFromPEMNormalized(pool *x509.CertPool, contents []byte) bool {
	added := false
	rest := contents
	for {
		block, remaining := pem.Decode(rest)
		if block == nil {
			break
		}
		rest = remaining
		der := block.Bytes
		if strings.EqualFold(strings.TrimSpace(block.Type), "TRUSTED CERTIFICATE") {
			der = trimX509AUX(der)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			continue
		}
		pool.AddCert(cert)
		added = true
	}
	return added
}

// trimX509AUX removes OpenSSL X509_AUX trust metadata appended after the
// certificate DER, keeping only the exact certificate encoding.
func trimX509AUX(der []byte) []byte {
	var raw asn1.RawValue
	rest, err := asn1.Unmarshal(der, &raw)
	if err != nil || len(rest) == 0 {
		return der
	}
	return der[:len(der)-len(rest)]
}

type proxyMITMRequestContext struct {
	host string
	port uint16
}

type proxyMITMContextKey struct{}

type proxyHTTPPolicyContext struct {
	host string
	port uint16
}

type proxyHTTPPolicyContextKey struct{}

func (s *ProxyServer) handleHTTPConnect(hostPort string, _ *goproxy.ProxyCtx) (*goproxy.ConnectAction, string) {
	parts, err := ParseProxyHostPort(hostPort, 443)
	if err != nil {
		return goproxy.OkConnect, hostPort
	}
	mode := s.httpMITMMode(parts.Host, parts.Port)
	if mode == proxySOCKS5MITMDisabled {
		return goproxy.OkConnect, hostPort
	}
	if mode == proxySOCKS5MITMDetectTLS {
		return &goproxy.ConnectAction{
			Action: goproxy.ConnectHijack,
			Hijack: func(request *http.Request, client net.Conn, _ *goproxy.ProxyCtx) {
				s.handleHTTPDetectTLS(request, client, parts.Host, parts.Port)
			},
		}, hostPort
	}
	return &goproxy.ConnectAction{
		Action: goproxy.ConnectHijack,
		Hijack: func(_ *http.Request, client net.Conn, _ *goproxy.ProxyCtx) {
			s.handleHTTPMITM(client, parts.Host, parts.Port)
		},
	}, hostPort
}

func (s *ProxyServer) httpMITMMode(host string, port uint16) proxySOCKS5MITMMode {
	policy := s.runtimePolicy()
	normalized := NormalizeProxyHost(host)
	// A configured plaintext destination must be intercepted with TLS-vs-
	// plaintext detection even in limited mode, so the plaintext broker can
	// enforce the limited-mode method restrictions (Rust brokered_tunnel).
	if policy.broker.HostRequiresHTTPInterception(normalized, port) {
		return proxySOCKS5MITMDetectTLS
	}
	if policy.settings.Mode == ProxyModeLimited || len(policy.mitmHooks[normalized]) > 0 {
		return proxySOCKS5MITMRequired
	}
	if policy.broker.HostRequiresMITM(normalized) {
		return proxySOCKS5MITMDetectTLS
	}
	return proxySOCKS5MITMDisabled
}

func (s *ProxyServer) handleHTTPDetectTLS(_ *http.Request, client net.Conn, host string, port uint16) {
	defer client.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	reader := bufio.NewReader(client)
	_ = client.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	first, err := reader.Peek(1)
	_ = client.SetReadDeadline(time.Time{})
	if err != nil || first[0] != 0x16 {
		if s.runtimePolicy().broker.HostRequiresHTTPInterception(host, port) {
			s.handlePlaintextHTTPTunnel(client, reader, host, port)
			return
		}
		s.proxyOpaqueTCP(client, reader, host, port)
		return
	}
	prefix, err := reader.Peek(3)
	if err != nil || prefix[1] != 0x03 || prefix[2] > 0x04 {
		s.proxyOpaqueTCP(client, reader, host, port)
		return
	}
	parsed, err := vhost.TLS(&proxyBufferedConn{Conn: client, reader: reader})
	if err != nil {
		return
	}
	_ = s.serveMITMHTTP(parsed, host, port)
}

func (s *ProxyServer) handleHTTPMITM(client net.Conn, host string, port uint16) {
	defer client.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	_ = s.serveMITMHTTP(client, host, port)
}

const plaintextTunnelInitialReadTimeout = 250 * time.Millisecond

// handlePlaintextHTTPTunnel intercepts plaintext HTTP/1.x traffic inside a
// CONNECT tunnel for a configured credential destination
// (network-proxy/src/credential_broker.rs + brokered_tunnel.rs, #44089/#44077).
// The buffered reader is only consumed once the request is confirmed to be a
// plain HTTP/1.x request without an Upgrade; anything else falls back to the
// opaque TCP relay with the buffered bytes intact.
func (s *ProxyServer) handlePlaintextHTTPTunnel(client net.Conn, reader *bufio.Reader, host string, port uint16) {
	policy := s.runtimePolicy()
	header, ok := peekTunnelHTTPHeader(client, reader)
	kind, routable := classifyPlaintextTunnelRequest(header, host, port)
	if !ok || !routable {
		if policy.settings.Mode == ProxyModeLimited {
			// Rust rejects opaque traffic through a brokered destination in
			// limited mode instead of relaying it unbrokered.
			writePlaintextTunnelResponse(client, nil, http.StatusForbidden)
			return
		}
		s.proxyOpaqueTCP(client, reader, host, port)
		return
	}
	if kind == plaintextTunnelRequestUpgrade {
		if policy.settings.Mode == ProxyModeLimited {
			writePlaintextTunnelResponse(client, nil, http.StatusForbidden)
			return
		}
		s.handlePlaintextTunnelUpgrade(client, reader, host, port)
		return
	}
	if kind == plaintextTunnelRequestHTTP2 {
		s.handlePlaintextTunnelHTTP2(client, reader, host, port)
		return
	}
	defer client.Close()
	// Egress is direct for a brokered plaintext tunnel; the proxy is the client
	// already, so no upstream proxy is configured.
	transport := &http.Transport{
		Proxy:             nil,
		ForceAttemptHTTP2: false,
		DialContext:       (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
	}
	defer transport.CloseIdleConnections()
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	for {
		_ = client.SetReadDeadline(time.Time{})
		request, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		if request.URL == nil {
			_ = request.Body.Close()
			return
		}
		request.URL.Scheme = "http"
		request.URL.Host = target
		request.RequestURI = ""
		// Keep requests bound to the authorized tunnel destination (Rust
		// brokered_tunnel rejects mismatched authorities).
		if !plaintextTunnelAuthorityMatches(request, host, port) {
			writePlaintextTunnelResponse(client, request, http.StatusBadRequest)
			return
		}
		if reason := s.blockReasonFor(context.Background(), request.Method, ProxyProtocolHTTP, host, port, client.RemoteAddr().String()); reason != "" {
			writePlaintextTunnelResponse(client, request, http.StatusForbidden)
			return
		}
		removeProxyHopByHopRequestHeaders(request.Header)
		request.Header.Del("Proxy-Connection")
		request.Header.Del(ToolCallAttributionHeader)
		policy.broker.InjectRequestHeadersForDestination("http", host, port, request.URL.Path, map[string][]string(request.Header))
		response, err := transport.RoundTrip(request)
		if err != nil {
			writePlaintextTunnelResponse(client, request, http.StatusBadGateway)
			return
		}
		writeErr := response.Write(client)
		_ = response.Body.Close()
		if writeErr != nil || request.Close || response.Close {
			return
		}
	}
}

// peekTunnelHTTPHeader returns the request header block without consuming it,
// mirroring the initial-read timeout of the Rust brokered tunnel.
func peekTunnelHTTPHeader(client net.Conn, reader *bufio.Reader) ([]byte, bool) {
	if reader == nil {
		return nil, false
	}
	const maxHeaderBytes = 16 << 10
	_ = client.SetReadDeadline(time.Now().Add(plaintextTunnelInitialReadTimeout))
	defer client.SetReadDeadline(time.Time{})
	size := 0
	for {
		if size >= maxHeaderBytes {
			return nil, false
		}
		buffer, err := reader.Peek(size + 1)
		if err != nil {
			return nil, false
		}
		if bytes.Contains(buffer, []byte("\r\n\r\n")) {
			return append([]byte(nil), buffer...), true
		}
		size++
	}
}

type plaintextTunnelRequestKind uint8

const (
	plaintextTunnelRequestNormal plaintextTunnelRequestKind = iota
	plaintextTunnelRequestUpgrade
	plaintextTunnelRequestHTTP2
)

// classifyPlaintextTunnelRequest reports whether the peeked request can be
// brokered as plaintext HTTP/1.x and, if so, whether it is an Upgrade request
// (which is brokered by substituting credentials once and then relaying the
// upgraded connection). HTTP/2 prefaces, nested CONNECT, non-HTTP/1.x bytes, and
// requests bound to another authority stay on the opaque relay.
func classifyPlaintextTunnelRequest(header []byte, host string, port uint16) (plaintextTunnelRequestKind, bool) {
	if bytes.HasPrefix(header, []byte("PRI * HTTP/2.0\r\n\r\n")) {
		// HTTP/2 cleartext (prior knowledge): the :authority is inside the
		// HEADERS frame, and the broker only ever forwards to the tunnel target.
		return plaintextTunnelRequestHTTP2, true
	}
	request, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(header)))
	if err != nil {
		return plaintextTunnelRequestNormal, false
	}
	_ = request.Body.Close()
	if request.ProtoMajor != 1 || request.ProtoMinor > 1 || request.Method == http.MethodConnect {
		return plaintextTunnelRequestNormal, false
	}
	if !plaintextTunnelAuthorityMatches(request, host, port) {
		return plaintextTunnelRequestNormal, false
	}
	if request.Header.Get("Upgrade") != "" || strings.Contains(strings.ToLower(request.Header.Get("Connection")), "upgrade") {
		return plaintextTunnelRequestUpgrade, true
	}
	return plaintextTunnelRequestNormal, true
}

// plaintextTunnelRequestAllowed reports whether the peeked request is a plain
// (non-upgrade) HTTP/1.x request bound to the tunnel destination.
func plaintextTunnelRequestAllowed(header []byte, host string, port uint16) bool {
	kind, ok := classifyPlaintextTunnelRequest(header, host, port)
	return ok && kind == plaintextTunnelRequestNormal
}

// handlePlaintextTunnelHTTP2 brokers an HTTP/2 cleartext (h2c) tunnel: the
// tunnel connection is served as an HTTP/2 server and every request is
// forwarded over a fresh h2c connection to the tunnel destination with
// URL-scoped credential substitution (#44089).
func (s *ProxyServer) handlePlaintextTunnelHTTP2(client net.Conn, reader *bufio.Reader, host string, port uint16) {
	defer client.Close()
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	transport := &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, _ string, _ *tls.Config) (net.Conn, error) {
			return (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, network, target)
		},
	}
	defer transport.CloseIdleConnections()
	policy := s.runtimePolicy()
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if reason := s.blockReasonFor(request.Context(), request.Method, ProxyProtocolHTTP, host, port, client.RemoteAddr().String()); reason != "" {
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		outgoing := request.Clone(request.Context())
		outgoing.URL.Scheme = "http"
		outgoing.URL.Host = target
		outgoing.RequestURI = ""
		outgoing.Header = request.Header.Clone()
		removeProxyHopByHopRequestHeaders(outgoing.Header)
		outgoing.Header.Del(ToolCallAttributionHeader)
		policy.broker.InjectRequestHeadersForDestination("http", host, port, outgoing.URL.Path, map[string][]string(outgoing.Header))
		response, err := transport.RoundTrip(outgoing)
		if err != nil {
			writer.WriteHeader(http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for key, values := range response.Header {
			if isProxyHopByHopHeader(key) {
				continue
			}
			for _, value := range values {
				writer.Header().Add(key, value)
			}
		}
		writer.WriteHeader(response.StatusCode)
		_, _ = io.Copy(writer, response.Body)
	})
	server := &http2.Server{}
	server.ServeConn(&proxyBufferedConn{Conn: client, reader: reader}, &http2.ServeConnOpts{Handler: handler})
}

func isProxyHopByHopHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "connection", "keep-alive", "proxy-connection", "proxy-authenticate", "proxy-authorization",
		"te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

// handlePlaintextTunnelUpgrade brokers an Upgrade request (for example a
// plaintext WebSocket handshake) by substituting the real credential once and
// then relaying the upgraded connection in both directions (#44089).
func (s *ProxyServer) handlePlaintextTunnelUpgrade(client net.Conn, reader *bufio.Reader, host string, port uint16) {
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	defer client.Close()
	if request.URL == nil || !plaintextTunnelAuthorityMatches(request, host, port) {
		writePlaintextTunnelResponse(client, request, http.StatusBadRequest)
		return
	}
	if reason := s.blockReasonFor(context.Background(), request.Method, ProxyProtocolHTTP, host, port, client.RemoteAddr().String()); reason != "" {
		writePlaintextTunnelResponse(client, request, http.StatusForbidden)
		return
	}
	request.URL.Scheme = "http"
	request.URL.Host = net.JoinHostPort(host, strconv.Itoa(int(port)))
	request.RequestURI = ""
	request.Header.Del(ToolCallAttributionHeader)
	s.runtimePolicy().broker.InjectRequestHeadersForDestination("http", host, port, request.URL.Path, map[string][]string(request.Header))
	upstream, err := net.DialTimeout("tcp", request.URL.Host, 30*time.Second)
	if err != nil {
		writePlaintextTunnelResponse(client, request, http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	_ = client.SetDeadline(time.Time{})
	if err := request.Write(upstream); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, reader)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		done <- struct{}{}
	}()
	<-done
}

func plaintextTunnelAuthorityMatches(request *http.Request, host string, port uint16) bool {
	if request == nil {
		return false
	}
	authority := strings.TrimSpace(request.Host)
	if authority == "" && request.URL != nil {
		authority = strings.TrimSpace(request.URL.Host)
	}
	if authority == "" {
		// HTTP/1.0 without a Host header is still bound to the tunnel target.
		return true
	}
	parsedHost, parsedPort, err := net.SplitHostPort(authority)
	if err != nil {
		parsedHost = authority
		parsedPort = ""
	}
	if !strings.EqualFold(NormalizeProxyHost(parsedHost), NormalizeProxyHost(host)) {
		return false
	}
	if parsedPort != "" && parsedPort != strconv.Itoa(int(port)) {
		return false
	}
	return true
}

func writePlaintextTunnelResponse(client net.Conn, request *http.Request, status int) {
	if request == nil {
		request = &http.Request{Method: http.MethodGet, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}
	}
	response := &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{"Content-Length": []string{"0"}},
		Body:       http.NoBody,
		Request:    request,
	}
	_ = response.Write(client)
}

func (s *ProxyServer) handleHTTPRequest(request *http.Request, ctx *goproxy.ProxyCtx) (*http.Request, *http.Response) {
	policy := s.runtimePolicy()
	ApplyProxyHeaderInjections(request, policy.headerInjections)
	host := proxyHTTPDestinationHost(request)
	requestPort := uint16(80)
	policyChecked := false
	isMITM := false
	var mitmMetadata proxyMITMRequestContext
	if metadata, ok := ctx.UserData.(proxyMITMRequestContext); ok {
		isMITM = true
		mitmMetadata = metadata
		requestPort = metadata.port
		if metadata.host != "" {
			host = metadata.host
		}
	}
	if metadata, ok := request.Context().Value(proxyMITMContextKey{}).(proxyMITMRequestContext); ok {
		isMITM = true
		mitmMetadata = metadata
		requestPort = metadata.port
		if metadata.host != "" {
			host = metadata.host
		}
	}
	if metadata, ok := request.Context().Value(proxyHTTPPolicyContextKey{}).(proxyHTTPPolicyContext); ok {
		policyChecked = true
		requestPort = metadata.port
		if metadata.host != "" {
			host = metadata.host
		}
	}
	if isMITM && !proxyRequestHostMatchesTarget(request.Host, mitmMetadata.host, mitmMetadata.port) {
		return request, proxyBadRequestResponse(request, "host mismatch")
	}
	if !policyChecked {
		if reason := s.blockReasonFor(request.Context(), request.Method, ProxyProtocolHTTP, host, requestPort, request.RemoteAddr); reason != "" {
			return request, proxyBlockedHTTPResponse(request, reason)
		}
	}
	// Rust #61860: never forward a caller-supplied attribution header.
	request.Header.Del(ToolCallAttributionHeader)
	scheme := "http"
	if isMITM {
		scheme = "https"
	}
	path := "/"
	if request.URL != nil && request.URL.Path != "" {
		path = request.URL.Path
	}
	injectCredentials := isMITM || policy.settings.DangerouslyAllowPlaintextCredentialInjection
	var credentialDestinations []string
	if injectCredentials {
		credentialDestinations = append(credentialDestinations, proxyCredentialDestination(scheme, host, requestPort, path))
		if !isMITM {
			// Rust also scopes a host-level destination when unrestricted
			// plaintext injection is enabled (http_proxy.rs:1010-1020).
			credentialDestinations = append(credentialDestinations, NormalizeProxyHost(host))
		}
	}
	// The hook policy is evaluated on the request as it arrived, before any
	// brokered dummy credential is replaced: an unhooked provider alias bound to
	// a hooked host must not receive the real credential (#52661,
	// network-proxy/src/http_proxy.rs:910-975).
	var awsSigner *AWSSigV4Signer
	var awsGuest *awsGuestSignature
	var substitution *BodySecretSubstitution
	bodyFramingSupported := bodySubstitutionHeadersSupported(request.Header)
	if isMITM || injectCredentials {
		origin := ProxyHookOrigin{Scheme: scheme, Port: int(requestPort)}
		evaluation := evaluateProxyMITMHookRequest(policy.mitmHooks, policy.broker, host, origin, NewProxyHTTPRequestFromHTTP(request), credentialDestinations)
		switch evaluation.Kind {
		case ProxyHookEvaluationHookedNoMatch:
			return request, proxyBlockedHTTPResponse(request, ProxyReasonMITMHookDenied)
		case ProxyHookEvaluationMatched:
			if !proxyPlaceholdersMatch(origin, request.Header, evaluation.Actions) {
				return request, proxyBlockedHTTPResponse(request, ProxyReasonMITMHookDenied)
			}
			if isMITM {
				// Select the guest credential from the request as it arrived,
				// before hook actions and brokered credentials rewrite headers.
				if evaluation.Actions.AWSSigV4 != nil {
					guest, err := evaluation.Actions.AWSSigV4.Plan(request, PreserveSigningHeaders(request.Header))
					if err != nil {
						return request, proxyBlockedHTTPResponse(request, ProxyReasonMITMHookDenied)
					}
					if guest != nil {
						awsSigner = evaluation.Actions.AWSSigV4
						awsGuest = guest
					}
				}
				if evaluation.Actions.BodySecretSubstitution != nil {
					substitution = evaluation.Actions.BodySecretSubstitution
				}
				applyProxyMITMHookActions(request.Header, evaluation.Actions)
			}
		}
	}
	if injectCredentials {
		policy.broker.InjectRequestHeadersForDestination(scheme, host, requestPort, path, request.Header)
	}
	removeProxyHopByHopRequestHeaders(request.Header)
	if !isMITM {
		// Rust #61860: plaintext HTTP requests carry attribution only when the
		// selected upstream is the designated endpoint.
		if value := s.upstreamAttributionHeaderForRequest(request); value != "" {
			request.Header.Set(ToolCallAttributionHeader, value)
		}
	}
	if substitution != nil {
		if err := substitution.Apply(request, bodyFramingSupported); err != nil {
			return request, proxyBlockedHTTPResponse(request, ProxyReasonMITMHookDenied)
		}
	}
	if awsSigner != nil && awsGuest != nil {
		if request.URL != nil && request.URL.Scheme == "" {
			request.URL.Scheme = scheme
		}
		if err := awsSigner.Sign(request, awsGuest); err != nil {
			return request, proxyBlockedHTTPResponse(request, ProxyReasonMITMHookDenied)
		}
		request.TransferEncoding = nil
	}
	return request, nil
}

func (s *ProxyServer) connectBlockReason(host string, port uint16) string {
	_ = port
	if s.shouldMITM(host) && s.mitm == nil {
		return ProxyReasonMITMRequired
	}
	return ""
}

func (s *ProxyServer) shouldMITM(host string) bool {
	policy := s.runtimePolicy()
	normalized := NormalizeProxyHost(host)
	return policy.settings.Mode == ProxyModeLimited || len(policy.mitmHooks[normalized]) > 0 || policy.broker.HostRequiresMITM(normalized)
}

func proxyHTTPDestinationHost(request *http.Request) string {
	if request == nil {
		return ""
	}
	if request.URL != nil && request.URL.Hostname() != "" {
		return request.URL.Hostname()
	}
	parts, err := ParseProxyHostPort(request.Host, 80)
	if err != nil {
		return request.Host
	}
	return parts.Host
}

// proxyCredentialDestination mirrors the credential destination string Rust
// builds for hook evaluation and injection (network-proxy/src/mitm.rs:80-90,
// network-proxy/src/http_proxy.rs:1005-1029, #52661): scheme, authority with
// the default port omitted, and the request path with a server-wide OPTIONS
// target normalized to "/".
func proxyCredentialDestination(scheme string, host string, port uint16, path string) string {
	defaultPort := uint16(443)
	if strings.EqualFold(scheme, "http") {
		defaultPort = 80
	}
	authority := host
	switch {
	case strings.Contains(host, ":") && port == defaultPort:
		authority = "[" + host + "]"
	case strings.Contains(host, ":"):
		authority = "[" + host + "]:" + strconv.Itoa(int(port))
	case port == defaultPort:
	default:
		authority = host + ":" + strconv.Itoa(int(port))
	}
	if path == "" || path == "*" {
		path = "/"
	}
	return scheme + "://" + authority + path
}

func proxyBlockedHTTPResponse(request *http.Request, reason string) *http.Response {
	blocked := ProxyBlockedTextResponse(reason)
	response := goproxy.NewResponse(request, goproxy.ContentTypeText, blocked.Status, blocked.Body)
	for key, value := range blocked.Headers {
		response.Header.Set(key, value)
	}
	return response
}

func proxyBadRequestResponse(request *http.Request, message string) *http.Response {
	return goproxy.NewResponse(request, goproxy.ContentTypeText, http.StatusBadRequest, message)
}

// proxyPlaceholdersMatch mirrors Rust's placeholders_match: a placeholder-bound
// secret is substituted only for HTTPS on 443 when the guest sent exactly that
// whole header value once.
func proxyPlaceholdersMatch(origin ProxyHookOrigin, headers http.Header, actions ProxyMITMHookActions) bool {
	for _, header := range actions.InjectRequestHeaders {
		if header.Placeholder == "" {
			continue
		}
		if !strings.EqualFold(origin.Scheme, "https") || origin.Port != 443 {
			return false
		}
		values := headers.Values(header.Name)
		if len(values) != 1 || values[0] != header.Placeholder {
			return false
		}
	}
	return true
}

func applyProxyMITMHookActions(headers http.Header, actions ProxyMITMHookActions) {
	for _, name := range actions.StripRequestHeaders {
		headers.Del(name)
	}
	for _, header := range actions.InjectRequestHeaders {
		headers.Set(header.Name, header.Value)
	}
}

func removeProxyHopByHopRequestHeaders(headers http.Header) {
	for _, value := range headers.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if name := strings.TrimSpace(token); name != "" {
				headers.Del(name)
			}
		}
	}
	for _, name := range []string{"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "Trailer", "Transfer-Encoding", "Upgrade", "Te"} {
		headers.Del(name)
	}
}

func validateAbsoluteFormHostHeader(request *http.Request) error {
	if request == nil || request.Method == http.MethodConnect || request.URL == nil || request.URL.Scheme == "" || request.Host == "" {
		return nil
	}
	return validateAbsoluteFormTarget(request.URL.String(), request.Host)
}

func validateAbsoluteFormTarget(rawURI string, rawHost string) error {
	parsed, err := url.Parse(rawURI)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || rawHost == "" {
		return err
	}
	defaultPort := uint16(80)
	if strings.EqualFold(parsed.Scheme, "https") {
		defaultPort = 443
	}
	target, err := ParseProxyHostPort(parsed.Host, defaultPort)
	if err != nil {
		return err
	}
	header, err := ParseProxyHostPort(rawHost, defaultPort)
	if err != nil {
		return fmt.Errorf("invalid Host header")
	}
	if NormalizeProxyHost(header.Host) != NormalizeProxyHost(target.Host) || header.Port != target.Port {
		return fmt.Errorf("Host header does not match request target")
	}
	if !hostHasExplicitPort(rawHost) && !isDefaultProxyPort(parsed.Scheme, target.Port) {
		return fmt.Errorf("Host header does not match request target")
	}
	return nil
}

func proxyRequestHostMatchesTarget(requestHost string, targetHost string, targetPort uint16) bool {
	if requestHost == "" {
		return true
	}
	parts, err := ParseProxyHostPort(requestHost, 443)
	if err != nil {
		return false
	}
	return NormalizeProxyHost(parts.Host) == NormalizeProxyHost(targetHost) && parts.Port == targetPort
}

func hostHasExplicitPort(host string) bool {
	if strings.HasPrefix(host, "[") {
		_, port, err := net.SplitHostPort(host)
		return err == nil && port != ""
	}
	_, port, err := net.SplitHostPort(host)
	return err == nil && port != ""
}

func isDefaultProxyPort(scheme string, port uint16) bool {
	return strings.EqualFold(scheme, "http") && port == 80 || strings.EqualFold(scheme, "https") && port == 443
}

func proxyUpstreamFunc(enabled bool, env map[string]string) func(*http.Request) (*url.URL, error) {
	if !enabled {
		return nil
	}
	config := ProxyUpstreamConfigFromEnv(env)
	return func(request *http.Request) (*url.URL, error) {
		secure := request != nil && request.URL != nil && request.URL.Scheme == "https"
		address := (&config).ProxyForProtocol(secure)
		if address == nil {
			return nil, nil
		}
		value := address.Raw
		if value != "" && !hasURLScheme(value) {
			value = "http://" + value
		}
		return url.Parse(value)
	}
}

func hasURLScheme(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme != ""
}

func (s *ProxyServer) serveSOCKS5() error {
	policy := s.runtimePolicy()
	options := []socks5.Option{
		socks5.WithRule(proxySOCKS5Rule{server: s}),
		socks5.WithResolver(proxySOCKS5Resolver{}),
		socks5.WithDial(s.dialSOCKS5Target),
		socks5.WithConnectMiddleware(s.handleSOCKS5MITM),
	}
	if !policy.settings.EnableSocks5UDP {
		options = append(options, socks5.WithAssociateHandle(func(_ context.Context, writer io.Writer, _ *socks5.Request) error {
			return socks5.SendReply(writer, statute.RepCommandNotSupported, nil)
		}))
	}
	return socks5.NewServer(options...).Serve(s.socksListener)
}

type proxySOCKS5Resolver struct{}

func (proxySOCKS5Resolver) Resolve(ctx context.Context, _ string) (context.Context, net.IP, error) {
	// Keep the original FQDN through policy and MITM selection. The outbound dialer
	// resolves direct TCP/UDP targets only after those checks have passed.
	return ctx, nil, nil
}

type proxySOCKS5Rule struct {
	server *ProxyServer
}

func (r proxySOCKS5Rule) Allow(ctx context.Context, request *socks5.Request) (context.Context, bool) {
	if r.server == nil || request == nil {
		return ctx, false
	}
	switch request.Command {
	case statute.CommandConnect:
		policy := r.server.runtimePolicy()
		host, port := socks5Destination(request.RawDestAddr)
		if policy.settings.Mode == ProxyModeLimited && port != 443 {
			return ctx, false
		}
		if len(policy.mitmHooks[NormalizeProxyHost(host)]) > 0 && port != 443 {
			return ctx, false
		}
		if r.server.shouldMITM(host) && r.server.mitm == nil {
			return ctx, false
		}
		return ctx, r.server.blockReasonFor(ctx, "CONNECT", ProxyProtocolSocks5TCP, host, port, proxyAddrString(request.RemoteAddr)) == ""
	case statute.CommandAssociate:
		// When UDP is disabled the command handler returns CommandNotSupported. In limited
		// mode Rust still accepts ASSOCIATE and rejects every relayed datagram.
		return ctx, true
	default:
		return ctx, false
	}
}

var errSOCKS5MITMHandled = errors.New("SOCKS5 MITM connection handled")

func (s *ProxyServer) handleSOCKS5MITM(_ context.Context, writer io.Writer, request *socks5.Request) error {
	host, port := socks5Destination(request.RawDestAddr)
	mode := s.socks5MITMMode(host, port)
	if mode == proxySOCKS5MITMDisabled {
		return nil
	}
	client, ok := writer.(net.Conn)
	if !ok || s.mitm == nil {
		return fmt.Errorf("SOCKS5 MITM unavailable")
	}
	if err := socks5.SendReply(client, statute.RepSuccess, client.LocalAddr()); err != nil {
		return err
	}
	var source net.Conn = &proxyBufferedConn{Conn: client, reader: request.Reader}
	if mode == proxySOCKS5MITMDetectTLS {
		reader := bufio.NewReader(source)
		_ = source.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		first, err := reader.Peek(1)
		_ = source.SetReadDeadline(time.Time{})
		if err != nil || first[0] != 0x16 {
			if s.runtimePolicy().broker.HostRequiresHTTPInterception(host, port) {
				s.handlePlaintextHTTPTunnel(client, reader, host, port)
				return errSOCKS5MITMHandled
			}
			s.proxySOCKS5Opaque(client, reader, host, port)
			return errSOCKS5MITMHandled
		}
		prefix, err := reader.Peek(3)
		if err != nil || prefix[1] != 0x03 || prefix[2] > 0x04 {
			s.proxySOCKS5Opaque(client, reader, host, port)
			return errSOCKS5MITMHandled
		}
		parsed, err := vhost.TLS(&proxyBufferedConn{Conn: source, reader: reader})
		if err != nil {
			return fmt.Errorf("parse SOCKS5 TLS ClientHello: %w", err)
		}
		source = parsed
	}
	err := s.serveMITMHTTP(source, host, port)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return errSOCKS5MITMHandled
}

type proxySOCKS5MITMMode uint8

const (
	proxySOCKS5MITMDisabled proxySOCKS5MITMMode = iota
	proxySOCKS5MITMRequired
	proxySOCKS5MITMDetectTLS
)

func (s *ProxyServer) socks5MITMMode(host string, port uint16) proxySOCKS5MITMMode {
	policy := s.runtimePolicy()
	normalized := NormalizeProxyHost(host)
	if policy.broker.HostRequiresHTTPInterception(normalized, port) {
		return proxySOCKS5MITMDetectTLS
	}
	if policy.settings.Mode == ProxyModeLimited || len(policy.mitmHooks[normalized]) > 0 {
		return proxySOCKS5MITMRequired
	}
	if policy.broker.HostRequiresMITM(normalized) {
		return proxySOCKS5MITMDetectTLS
	}
	return proxySOCKS5MITMDisabled
}

func (s *ProxyServer) proxySOCKS5Opaque(client net.Conn, reader io.Reader, host string, port uint16) {
	s.proxyOpaqueTCP(client, reader, host, port)
}

func (s *ProxyServer) proxyOpaqueTCP(client net.Conn, reader io.Reader, host string, port uint16) {
	target := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	proxy := tcpproxy.To(target)
	proxy.DialTimeout = 30 * time.Second
	proxy.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return s.dialCheckedTarget(ctx, network, address)
	}
	var peeked []byte
	if buffered, ok := reader.(*bufio.Reader); ok && buffered.Buffered() > 0 {
		peeked = make([]byte, buffered.Buffered())
		_, _ = io.ReadFull(buffered, peeked)
	}
	if validating, ok := client.(*proxyHTTPValidationConn); ok {
		client = validating.Conn
	}
	// Hand the underlying connection to tcpproxy so its TCP half-close
	// detection keeps working, and release the teardown registration once the
	// borrowed tunnel finishes (Rust #43884).
	if raw, release := unwrapProxyTracked(client); release != nil {
		client = raw
		defer release()
	}
	proxy.HandleConn(&tcpproxy.Conn{Conn: client, Peeked: peeked})
}

func (s *ProxyServer) serveMITMHTTP(source net.Conn, host string, port uint16) error {
	tlsConfig := s.mitm.config.TLSForHost(host).Clone()
	tlsConfig.NextProtos = []string{"h2", "http/1.1"}
	tlsClient := tls.Server(source, tlsConfig)
	if err := tlsClient.HandshakeContext(s.ctx); err != nil {
		return fmt.Errorf("MITM TLS handshake: %w", err)
	}
	target := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	handler := http.HandlerFunc(func(w http.ResponseWriter, inner *http.Request) {
		metadata := proxyMITMRequestContext{host: NormalizeProxyHost(host), port: port}
		outbound := inner.Clone(context.WithValue(inner.Context(), proxyMITMContextKey{}, metadata))
		outbound.URL.Scheme = "https"
		outbound.URL.Host = target
		s.httpProxy.ServeHTTP(w, outbound)
	})
	listener := newProxySingleConnListener(tlsClient)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 30 * time.Second}
	if tlsClient.ConnectionState().NegotiatedProtocol == "h2" {
		(&http2.Server{}).ServeConn(tlsClient, &http2.ServeConnOpts{Context: s.ctx, BaseConfig: server, Handler: handler})
		return nil
	}
	return server.Serve(listener)
}

type proxyBufferedConn struct {
	net.Conn
	reader io.Reader
}

func (c *proxyBufferedConn) Read(buffer []byte) (int, error) {
	return c.reader.Read(buffer)
}

type proxySingleConnListener struct {
	conn      net.Conn
	accepted  bool
	done      chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex
}

func newProxySingleConnListener(conn net.Conn) *proxySingleConnListener {
	return &proxySingleConnListener{conn: conn, done: make(chan struct{})}
}

func (l *proxySingleConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.accepted {
		l.accepted = true
		conn := &proxyCloseNotifyConn{Conn: l.conn, notify: l.signalDone}
		l.mu.Unlock()
		return conn, nil
	}
	l.mu.Unlock()
	<-l.done
	return nil, io.EOF
}

func (l *proxySingleConnListener) Close() error {
	l.signalDone()
	if l.conn == nil {
		return nil
	}
	return l.conn.Close()
}

func (l *proxySingleConnListener) Addr() net.Addr {
	if l.conn == nil {
		return &net.TCPAddr{}
	}
	return l.conn.LocalAddr()
}

func (l *proxySingleConnListener) signalDone() {
	l.closeOnce.Do(func() { close(l.done) })
}

type proxyCloseNotifyConn struct {
	net.Conn
	notify func()
}

func (c *proxyCloseNotifyConn) Close() error {
	c.notify()
	return c.Conn.Close()
}

func (s *ProxyServer) dialSOCKS5Target(ctx context.Context, network string, address string) (net.Conn, error) {
	if s.ctx != nil {
		ctx = s.ctx
	}
	if network == "udp" {
		host, portText, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		port, err := net.LookupPort("udp", portText)
		if err != nil {
			return nil, err
		}
		// UDP cannot ride an HTTP CONNECT tunnel, so it always dials directly.
		conn, err := s.dialCheckedTargetForProtocol(ctx, network, address, ProxyProtocolSocks5UDP)
		if err != nil {
			return nil, err
		}
		return &proxyPolicyUDPConn{Conn: conn, server: s, host: host, port: uint16(port)}, nil
	}
	if conn, used, err := s.dialSOCKSUpstreamTunnel(ctx, address); used {
		return conn, err
	}
	return s.dialCheckedTargetForProtocol(ctx, network, address, ProxyProtocolSocks5TCP)
}

type proxyPolicyUDPConn struct {
	net.Conn
	server *ProxyServer
	host   string
	port   uint16
}

func (c *proxyPolicyUDPConn) Write(payload []byte) (int, error) {
	if c.server == nil {
		return 0, fmt.Errorf("SOCKS5 UDP policy unavailable")
	}
	request := ProxyPolicyRequest{
		Protocol:      ProxyProtocolSocks5UDP,
		Host:          NormalizeProxyHost(c.host),
		Port:          c.port,
		EnvironmentID: c.server.environmentID,
		Method:        "ASSOCIATE",
	}
	if c.server.runtimePolicy().settings.Mode == ProxyModeLimited {
		decision := DenyProxyDecisionWithSource(ProxyReasonMethodNotAllowed, ProxyDecisionSourceModeGuard)
		c.server.emitProxyPolicyAudit(request, decision, false)
		return 0, fmt.Errorf("SOCKS5 UDP blocked: %s", decision.Reason)
	}
	decision := c.server.evaluateProxyPolicy(context.Background(), request)
	if !decision.Allow {
		return 0, fmt.Errorf("SOCKS5 UDP blocked: %s", decision.Reason)
	}
	return c.Conn.Write(payload)
}

// dialCheckedTarget dials a CONNECT-side target: the HTTP transport and the
// MITM forwarder both go through it.
func (s *ProxyServer) dialCheckedTarget(ctx context.Context, network string, address string) (net.Conn, error) {
	return s.dialCheckedTargetForProtocol(ctx, network, address, ProxyProtocolHTTP)
}

func (s *ProxyServer) dialCheckedTargetForProtocol(ctx context.Context, network string, address string, protocol ProxyProtocol) (net.Conn, error) {
	policy := s.runtimePolicy()
	settings := policy.settings
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	// Rust #56154: the connect-time re-check for an approved target still
	// honors an explicit denial, so a denial recorded after policy evaluation
	// cannot be bypassed by the already-authorized request.
	if policy.denyMatcher != nil && policy.denyMatcher.Match(host) {
		return nil, fmt.Errorf("network target rejected by policy")
	}
	dialer := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if ip := proxyIPLiteral(host); ip != nil {
		if !settings.AllowLocalBinding && IsNonPublicProxyIP(ip) {
			return nil, fmt.Errorf("network target rejected by policy")
		}
		// Rust #66295: an address literal is checked against deny and review
		// rules for every spelling that dials the same peer, including NAT64.
		if reason := s.resolvedAddressPolicyReason(ctx, protocol, host, port, ip); reason != "" {
			return nil, fmt.Errorf("network target rejected by policy: %s", reason)
		}
		return dialer.DialContext(ctx, network, address)
	}
	addresses, err := proxyLookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, resolved := range addresses {
		if !settings.AllowLocalBinding && IsNonPublicProxyIP(resolved.IP) {
			lastErr = fmt.Errorf("network target rejected by policy")
			continue
		}
		// Rust #60523: allowing a hostname must not bypass deny or review rules
		// written against the addresses it resolves to. A blocked resolution is
		// reported as a policy denial and the remaining addresses are skipped.
		if reason := s.resolvedAddressPolicyReason(ctx, protocol, host, port, resolved.IP); reason != "" {
			lastErr = fmt.Errorf("network target rejected by policy: %s", reason)
			continue
		}
		resolvedHost := resolved.IP.String()
		if resolved.Zone != "" {
			resolvedHost += "%" + resolved.Zone
		}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(resolvedHost, port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no addresses resolved for %s", host)
	}
	return nil, lastErr
}

// resolvedAddressPolicyReason applies destination-scoped deny and review rules
// to an address the proxy is about to dial (Rust #60523). The audit entry names
// the requested host, so a denial caused by a resolved address stays
// attributable to the request that triggered it.
func (s *ProxyServer) resolvedAddressPolicyReason(ctx context.Context, protocol ProxyProtocol, host string, portText string, ip net.IP) string {
	if s == nil || ip == nil {
		return ""
	}
	policy := s.runtimePolicy()
	if policy == nil || (policy.denyMatcher == nil && policy.reviewMatcher == nil) {
		return ""
	}
	port := uint16(0)
	if parsed, err := strconv.ParseUint(strings.TrimSpace(portText), 10, 16); err == nil {
		port = uint16(parsed)
	}
	request := ProxyPolicyRequest{
		Protocol:      protocol,
		Host:          NormalizeProxyHost(host),
		Port:          port,
		EnvironmentID: s.environmentID,
	}
	if policy.denyMatcher != nil && policy.denyMatcher.RestrictsIP(ip) {
		decision := DenyProxyDecisionWithSource(ProxyReasonDenied, ProxyDecisionSourceBaselinePolicy)
		s.emitProxyPolicyAudit(request, decision, false)
		s.recordBlockedRequest(ctx, request, decision, policy.settings.Mode)
		return decision.Reason
	}
	if policy.reviewMatcher != nil && policy.reviewMatcher.RestrictsIP(ip) {
		// A review rule scoped to this address is not satisfied by an
		// approval granted for the hostname, so the connection fails closed.
		decision := DenyProxyDecisionWithSource(ProxyReasonPolicyDenied, ProxyDecisionSourceBaselinePolicy)
		s.emitProxyPolicyAudit(request, decision, false)
		s.recordBlockedRequest(ctx, request, decision, policy.settings.Mode)
		return decision.Reason
	}
	return ""
}

// proxyIPSpellings lists the textual forms a restrictive rule may use for the
// same address: the canonical Go form, the four-byte IPv4 form, and the
// IPv4-mapped IPv6 form, so a rule written as ::ffff:10.0.0.5 also matches a
// resolved 10.0.0.5.
func proxyIPSpellings(ip net.IP) []string {
	if ip == nil {
		return nil
	}
	spellings := []string{ip.String()}
	if v4 := ip.To4(); v4 != nil {
		if text := v4.String(); !containsProxySpelling(spellings, text) {
			spellings = append(spellings, text)
		}
		// net.IP.String() renders an IPv4-mapped address as a dotted quad, so
		// the mapped spelling has to be formatted explicitly.
		if text := "::ffff:" + v4.String(); !containsProxySpelling(spellings, text) {
			spellings = append(spellings, text)
		}
	} else if v6 := ip.To16(); v6 != nil {
		if text := v6.String(); !containsProxySpelling(spellings, text) {
			spellings = append(spellings, text)
		}
	}
	return spellings
}

func containsProxySpelling(spellings []string, value string) bool {
	for _, spelling := range spellings {
		if spelling == value {
			return true
		}
	}
	return false
}

// dialSOCKSUpstreamTunnel forwards opaque SOCKS TCP through the configured HTTP
// CONNECT next hop (Rust #60523 TcpUpstreamProxy). The caller keeps the target
// policy decision; this only changes how the connection is established. used
// reports whether an upstream hop applies, so the caller falls back to a direct
// dial for loopback, local, or upstream-disabled traffic.
func (s *ProxyServer) dialSOCKSUpstreamTunnel(ctx context.Context, address string) (conn net.Conn, used bool, err error) {
	if s == nil {
		return nil, false, nil
	}
	if upstream := s.tcpUpstreamProxyValue(); upstream != nil {
		// Rust #61372: a provisioned next hop is mandatory for opaque SOCKS
		// TCP. Failures never fall back to a direct dial.
		conn, err := s.dialMandatoryTCPUpstream(ctx, upstream, address)
		return conn, true, err
	}
	policy := s.runtimePolicy()
	if policy == nil || !policy.settings.AllowUpstreamProxy || !s.mayUseUpstreamProxyForAddress(address) {
		return nil, false, nil
	}
	upstream := ProxyAddressForConnect(s.baseEnv)
	if upstream == nil || strings.TrimSpace(upstream.Host) == "" {
		return nil, false, nil
	}
	port := strings.TrimSpace(upstream.Port)
	if port == "" {
		port = "80"
	}
	upstreamAddress := net.JoinHostPort(upstream.Host, port)
	// Rust #60523 rejects an upstream hop that points back at this proxy: the
	// tunnel would re-enter the same listener forever.
	if s.listenerOwnsAddress(upstreamAddress) {
		return nil, true, fmt.Errorf("upstream proxy loop rejected: %s", upstreamAddress)
	}
	dialer := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	raw, err := dialer.DialContext(ctx, "tcp", upstreamAddress)
	if err != nil {
		return nil, true, fmt.Errorf("dial upstream proxy: %w", err)
	}
	tunnel, err := authenticateProxyTunnel(ctx, raw, address, upstream.Host, nil)
	if err != nil {
		_ = raw.Close()
		return nil, true, err
	}
	return tunnel, true, nil
}

// dialMandatoryTCPUpstream forwards one already-authorized SOCKS TCP target
// through the executor's provisioned HTTP CONNECT next hop (Rust #61372
// TcpUpstreamProxy::connect). Destination policy ran before this point; the
// checks here preserve the Rust restrictions on the target spelling and on
// tunnelling back into the upstream listener.
func (s *ProxyServer) dialMandatoryTCPUpstream(ctx context.Context, upstream *TcpUpstreamProxy, address string) (net.Conn, error) {
	policy := s.runtimePolicy()
	if policy == nil || !policy.settings.AllowUpstreamProxy {
		return nil, errors.New("upstream proxies are disabled by network policy")
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return nil, fmt.Errorf("invalid SOCKS TCP target port %q", portText)
	}
	targetHost := NormalizeProxyHost(host)
	upstreamAddress := upstream.Address()
	if upstreamAddress == "" {
		return nil, errors.New("TCP upstream proxy is unconfigured")
	}
	if uint16(port) == upstream.Port && targetHost == NormalizeProxyHost(upstream.Host) {
		return nil, errors.New("cannot tunnel back into the TCP upstream proxy")
	}
	authority := address
	targetIP := proxyIPLiteral(targetHost)
	if targetIP != nil {
		if reason := s.resolvedAddressPolicyReason(ctx, ProxyProtocolSocks5TCP, host, portText, targetIP); reason != "" {
			return nil, fmt.Errorf("IP destination cannot use the TCP upstream proxy: %s", reason)
		}
		if IsNonPublicProxyIP(targetIP) && !(s.proxyPrivateIPsViaUpstreamEnabled() && IsPrivateNetworkProxyIP(targetIP)) {
			return nil, errors.New("IP destination cannot use the TCP upstream proxy")
		}
		authority = net.JoinHostPort(targetIP.String(), portText)
	} else if targetHost == "localhost" || strings.HasSuffix(targetHost, ".localhost") || !s.permitsRemoteTCPDNS() {
		return nil, errors.New("destination requires local address enforcement")
	}
	dialer := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	raw, err := dialer.DialContext(ctx, "tcp", upstreamAddress)
	if err != nil {
		return nil, fmt.Errorf("dial TCP upstream proxy: %w", err)
	}
	if targetIP != nil && uint16(port) == upstream.Port {
		if peer, ok := raw.RemoteAddr().(*net.TCPAddr); ok && peer != nil && peer.IP.Equal(targetIP) {
			_ = raw.Close()
			return nil, errors.New("cannot tunnel back into the TCP upstream proxy")
		}
	}
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	tunnel, err := authenticateProxyTunnel(ctx, raw, authority, upstream.Host, nil)
	_ = raw.SetDeadline(time.Time{})
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return tunnel, nil
}

// permitsRemoteTCPDNS mirrors Rust's
// NetworkProxyState::permits_remote_tcp_dns: a hostname target may be sent to
// the upstream proxy only when local binding is allowed and no deny or review
// rule can constrain the addresses it resolves to.
func (s *ProxyServer) permitsRemoteTCPDNS() bool {
	if s == nil {
		return false
	}
	policy := s.runtimePolicy()
	if policy == nil {
		return false
	}
	return policy.settings.AllowLocalBinding &&
		!proxyPatternsMayRestrictIP(policy.settings.DeniedDomains()) &&
		!proxyPatternsMayRestrictIP(policy.settings.ReviewDomains)
}

// proxyPatternsMayRestrictIP reports whether any selector is written in an
// address-only spelling, including IPv4/IPv6 literals and numeric wildcards.
// Domain selectors never restrict an address the upstream proxy resolves.
func proxyPatternsMayRestrictIP(patterns []string) bool {
	for _, pattern := range patterns {
		value := strings.TrimSpace(pattern)
		if value == "" {
			continue
		}
		if value == "*" {
			return true
		}
		unbracketed := strings.Trim(value, "[]")
		if ip := net.ParseIP(strings.SplitN(unbracketed, "%", 2)[0]); ip != nil {
			return true
		}
		if !strings.ContainsAny(value, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_") {
			return true
		}
	}
	return false
}

// listenerOwnsAddress reports whether address is one of this proxy's own listen
// addresses, which would make an upstream hop a loop.
func (s *ProxyServer) listenerOwnsAddress(address string) bool {
	if s == nil {
		return false
	}
	listeners := []net.Listener{s.httpListener}
	if s.socksListener != nil {
		listeners = append(listeners, s.socksListener)
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return false
	}
	for _, listener := range listeners {
		if listener == nil {
			continue
		}
		listenHost, listenPort, splitErr := net.SplitHostPort(listener.Addr().String())
		if splitErr != nil || listenPort != port {
			continue
		}
		if listenHost == host || loopbackUpstreamHostsEqual(listenHost, host) {
			return true
		}
	}
	return false
}

// loopbackUpstreamHostsEqual treats a wildcard and loopback spelling of the same
// port as the same listener, so a loop is still caught when the proxy bound
// 0.0.0.0 and the upstream names 127.0.0.1.
func loopbackUpstreamHostsEqual(left, right string) bool {
	loopback := func(host string) bool {
		if host == "" || host == "0.0.0.0" || host == "::" {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
	return loopback(left) && loopback(right)
}

func socks5Destination(address *statute.AddrSpec) (string, uint16) {
	if address == nil {
		return "", 0
	}
	host := address.FQDN
	if host == "" {
		host = address.IP.String()
	}
	return host, uint16(address.Port)
}

func (s *ProxyServer) blockReason(method string, protocol ProxyProtocol, host string, port uint16) string {
	return s.blockReasonFor(context.Background(), method, protocol, host, port, "")
}

func (s *ProxyServer) blockReasonFor(ctx context.Context, method string, protocol ProxyProtocol, host string, port uint16, clientAddr string) string {
	decision := s.evaluateProxyPolicy(ctx, ProxyPolicyRequest{
		Protocol:      protocol,
		Host:          NormalizeProxyHost(host),
		Port:          port,
		EnvironmentID: s.environmentID,
		ClientAddr:    clientAddr,
		Method:        method,
	})
	if decision.Allow {
		return ""
	}
	return decision.Reason
}

func (s *ProxyServer) evaluateProxyPolicy(ctx context.Context, request ProxyPolicyRequest) ProxyDecision {
	policy := s.runtimePolicy()
	settings := policy.settings
	deny := func(reason string, source ProxyDecisionSource) ProxyDecision {
		decision := DenyProxyDecisionWithSource(reason, source)
		s.emitProxyPolicyAudit(request, decision, false)
		s.recordBlockedRequest(ctx, request, decision, settings.Mode)
		return decision
	}
	if !settings.Enabled {
		return deny(ProxyReasonProxyDisabled, ProxyDecisionSourceProxyState)
	}
	if request.Protocol == ProxyProtocolHTTP && !(&settings.Mode).AllowsMethod(request.Method) {
		return deny(ProxyReasonMethodNotAllowed, ProxyDecisionSourceModeGuard)
	}
	denyMatcher := policy.denyMatcher
	if denyMatcher == nil {
		denyMatcher, _ = CompileProxyDomainMatcher(settings.DeniedDomains(), true)
	}
	if denyMatcher.Match(request.Host) {
		return deny(ProxyReasonDenied, ProxyDecisionSourceBaselinePolicy)
	}
	allowlist := settings.AllowedDomains()
	allowMatcher := policy.allowMatcher
	if allowMatcher == nil {
		allowMatcher, _ = CompileProxyDomainMatcher(allowlist, false)
	}
	allowed := allowMatcher.Match(request.Host)
	// Rust #56154: managed review selectors precede every ordinary allow rule,
	// so a matching host is not yet authorized for the pre-approval DNS guard.
	needsReview := policy.reviewMatcher != nil && policy.reviewMatcher.Match(request.Host)
	if !settings.AllowLocalBinding {
		if baselineLocalBindingReason(request, allowlist, allowed && !needsReview, policy) != "" {
			return deny(ProxyReasonNotAllowedLocal, ProxyDecisionSourceBaselinePolicy)
		}
	}
	if !needsReview && len(allowlist) > 0 && allowed {
		decision := AllowProxyDecision()
		decision.Source = ProxyDecisionSourceBaselinePolicy
		decision.Reason = "allow"
		s.emitProxyPolicyAudit(request, decision, false)
		s.recordBlockedRequest(ctx, request, decision, settings.Mode)
		return decision
	}
	if s.policyDecider != nil {
		decision := s.policyDecider.Decide(ctx, request)
		decision.Source = ProxyDecisionSourceDecider
		if decision.Allow {
			// Rust #51650: approval permits DNS, but cannot bypass private-address
			// or explicit deny policy. Re-run the local/private guard for the now
			// authorized host before honoring the approval, so an approved host
			// that resolves (or rebinds) to a non-public address is still rejected.
			if !settings.AllowLocalBinding && approvedLocalBindingReason(request, allowlist, policy) != "" {
				return deny(ProxyReasonNotAllowedLocal, ProxyDecisionSourceBaselinePolicy)
			}
			decision.Reason = ProxyReasonNotAllowed
			s.emitProxyPolicyAudit(request, decision, true)
			return decision
		}
		if decision.Reason == "" {
			decision.Reason = ProxyReasonNotAllowed
		}
		if decision.Decision == "" {
			decision.Decision = ProxyPolicyDecisionDeny
		}
		s.emitProxyPolicyAudit(request, decision, false)
		return decision
	}
	return deny(ProxyReasonNotAllowed, ProxyDecisionSourceBaselinePolicy)
}

// baselineLocalBindingReason applies the pre-approval local/private guard.
// Rust #51650: resolving a hostname discloses it to DNS, so the DNS-backed
// branch only runs for a host that is already allowlisted. A request that is
// merely *decidable* (policyDecider configured) is not yet authorized to touch
// DNS; an approval grants that later, in approvedLocalBindingReason.
func baselineLocalBindingReason(request ProxyPolicyRequest, allowlist []string, authorized bool, policy *proxyRuntimePolicy) string {
	if handled, reason := literalLocalBindingReason(request, allowlist, policy); handled {
		return reason
	}
	if authorized && proxyHostResolvesToNonPublicIP(request.Host, request.Port) {
		return ProxyReasonNotAllowedLocal
	}
	return ""
}

// approvedLocalBindingReason re-runs the local/private guard for an authorized
// host. Approval grants DNS (so the lookup runs even for a host without a
// persisted allowlist entry), but it cannot bypass the private-address
// restriction. Mirrors Rust #51650's
// host_blocked_with_local_binding(HostAuthorization::Approved) recheck after
// the decider, and its inner-HTTPS re-check after an approved CONNECT.
func approvedLocalBindingReason(request ProxyPolicyRequest, allowlist []string, policy *proxyRuntimePolicy) string {
	if handled, reason := literalLocalBindingReason(request, allowlist, policy); handled {
		return reason
	}
	if proxyHostResolvesToNonPublicIP(request.Host, request.Port) {
		return ProxyReasonNotAllowedLocal
	}
	return ""
}

// literalLocalBindingReason classifies an explicit local/private literal without
// any DNS lookup. handled reports whether the host was such a literal, so the
// caller must not additionally fall through to the DNS-backed branch (mirrors
// the original `if literal { .. } else if resolves_non_public { .. }`).
func literalLocalBindingReason(request ProxyPolicyRequest, allowlist []string, policy *proxyRuntimePolicy) (handled bool, reason string) {
	normalizedHost := request.Host
	parsedHost, _ := ParseProxyHost(normalizedHost)
	if ip := proxyIPLiteral(normalizedHost); IsNonPublicProxyIP(ip) || IsLoopbackProxyHost(parsedHost) {
		if !explicitLocalGrantAllowed(policy, allowlist, normalizedHost) {
			return true, ProxyReasonNotAllowedLocal
		}
		return true, ""
	}
	return false, ""
}

// explicitLocalGrantAllowed mirrors Rust #62882's explicit_local_allow check: the
// effective policy must name the literal, and an attached executor's grant must
// also satisfy the controller's allowlist constraints. A standalone proxy may
// narrow a managed wildcard to an explicit local grant.
func explicitLocalGrantAllowed(policy *proxyRuntimePolicy, allowlist []string, host string) bool {
	if !explicitLocalProxyAllowlisted(allowlist, host) {
		return false
	}
	if policy == nil {
		return true
	}
	constraints := policy.constraints
	if policy.standalone && constraints.AllowlistExpansionEnabled == nil {
		return true
	}
	if constraints.AllowlistExpansionEnabled != nil && *constraints.AllowlistExpansionEnabled {
		return true
	}
	if constraints.AllowedDomains == nil {
		return true
	}
	return explicitLocalProxyAllowlisted(*constraints.AllowedDomains, host)
}

const maxProxyBlockedEvents = 200

func (s *ProxyServer) recordBlockedRequest(ctx context.Context, request ProxyPolicyRequest, decision ProxyDecision, mode ProxyMode) {
	if s == nil || decision.Allow {
		return
	}
	port := request.Port
	entry := ProxyBlockedRequest{
		Host:      request.Host,
		Reason:    decision.Reason,
		Client:    request.ClientAddr,
		Method:    request.Method,
		Mode:      &mode,
		Protocol:  string(request.Protocol),
		Decision:  string(decision.Decision),
		Source:    decision.Source,
		Port:      &port,
		Timestamp: time.Now().Unix(),
	}
	s.blockedMu.Lock()
	s.blockedEvents = append(s.blockedEvents, entry)
	s.blockedTotal++
	if len(s.blockedEvents) > maxProxyBlockedEvents {
		s.blockedEvents = append([]ProxyBlockedRequest(nil), s.blockedEvents[len(s.blockedEvents)-maxProxyBlockedEvents:]...)
	}
	total := s.blockedTotal
	buffered := len(s.blockedEvents)
	s.blockedMu.Unlock()
	if encoded, err := json.Marshal(entry); err == nil {
		slog.Debug("CODEX_NETWORK_POLICY_VIOLATION " + string(encoded))
	}
	slog.Debug("recorded blocked request telemetry", "total", total, "host", entry.Host, "reason", entry.Reason, "decision", entry.Decision, "source", entry.Source, "protocol", entry.Protocol, "port", port, "buffered", buffered)
	if s.blocked != nil {
		s.blocked.OnBlockedRequest(ctx, entry)
	}
}

func (s *ProxyServer) emitProxyPolicyAudit(request ProxyPolicyRequest, decision ProxyDecision, policyOverride bool) {
	value := "allow"
	if !decision.Allow {
		value = string(decision.Decision)
		if value == "" {
			value = string(ProxyPolicyDecisionDeny)
		}
	}
	metadata := s.auditMetadata
	if s.auditProvider != nil {
		metadata = s.auditProvider(request)
	}
	event := ProxyPolicyAuditEvent{
		Request:        request,
		Timestamp:      time.Now().UTC().Format(time.RFC3339Nano),
		Scope:          "domain",
		Method:         request.Method,
		Client:         request.ClientAddr,
		Decision:       value,
		Source:         decision.Source,
		Reason:         decision.Reason,
		PolicyOverride: policyOverride,
		Metadata:       metadata,
	}
	logProxyPolicyAudit(event)
	if s.auditSink != nil {
		s.auditSink(event)
	}
}

func proxyAddrString(address net.Addr) string {
	if address == nil {
		return ""
	}
	return address.String()
}

func explicitLocalProxyAllowlisted(allowlist []string, host string) bool {
	unscoped := unscopedIPLiteral(host)
	for _, pattern := range allowlist {
		trimmed := strings.TrimSpace(pattern)
		if trimmed == "*" || strings.ContainsAny(trimmed, "*?") {
			continue
		}
		normalized := NormalizeProxyHost(trimmed)
		if normalized == host || unscoped != "" && normalized == unscoped {
			return true
		}
	}
	return false
}

func proxyHostResolvesToNonPublicIP(host string, _ uint16) bool {
	if host == "" || proxyIPLiteral(host) != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addresses, err := proxyLookupIPAddr(ctx, host)
	if err != nil {
		return true
	}
	if len(addresses) == 0 {
		return true
	}
	for _, address := range addresses {
		if IsNonPublicProxyIP(address.IP) {
			return true
		}
	}
	return false
}

func proxyIPLiteral(host string) net.IP {
	if ip := net.ParseIP(host); ip != nil {
		return ip
	}
	return net.ParseIP(unscopedIPLiteral(host))
}

func proxyRequestDestination(request *http.Request) (string, uint16, error) {
	value := request.Host
	defaultPort := uint16(80)
	if request.Method == http.MethodConnect {
		value = request.RequestURI
		defaultPort = 443
	} else if request.URL != nil && request.URL.Host != "" {
		value = request.URL.Host
		if request.URL.Scheme == "https" {
			defaultPort = 443
		}
	}
	parts, err := ParseProxyHostPort(value, defaultPort)
	if err != nil {
		return "", 0, err
	}
	return parts.Host, parts.Port, nil
}

func writeProxyBlockedResponse(w http.ResponseWriter, reason string) {
	response := ProxyBlockedTextResponse(reason)
	for key, value := range response.Headers {
		w.Header().Set(key, value)
	}
	w.WriteHeader(response.Status)
	_, _ = io.WriteString(w, response.Body)
}

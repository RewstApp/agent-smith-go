package utils

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// privateCA mints a CA no system trusts, and returns a pool holding the
// system store plus it with the TLS configuration of a server on 127.0.0.1
// whose certificate it issued.
func privateCA(t *testing.T, name string) (*x509.CertPool, *tls.Config) {
	t.Helper()
	issue := func(
		tmpl, parent *x509.Certificate,
		parentKey *ecdsa.PrivateKey,
	) (*x509.Certificate, *ecdsa.PrivateKey) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		tmpl.BasicConstraintsValid = true
		if parent == nil {
			parent, parentKey = tmpl, key
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert, key
	}
	ca, caKey := issue(&x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		IsCA:         true,
		KeyUsage:     x509.KeyUsageCertSign,
	}, nil, nil)
	leaf, leafKey := issue(&x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca, caKey)

	pool, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(ca)
	return pool, &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{
			{Certificate: [][]byte{leaf.Raw, ca.Raw}, PrivateKey: leafKey},
		},
	}
}

// serve starts h, over TLS when cfg is set, without logging refused
// handshakes.
func serve(t *testing.T, cfg *tls.Config, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	if cfg == nil {
		srv.Start()
	} else {
		srv.TLS = cfg
		srv.EnableHTTP2 = true
		srv.StartTLS()
	}
	t.Cleanup(srv.Close)
	return srv
}

// tunnelProxy is an HTTP proxy that carries CONNECT tunnels and counts them;
// an https:// proxy when cfg is set.
func tunnelProxy(t *testing.T, cfg *tls.Config) (*url.URL, *atomic.Int32) {
	t.Helper()
	var connects atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			connects.Add(1)
			up, err := net.Dial("tcp", r.Host)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer func() { _ = up.Close() }()
			down, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = down.Close() }()
			_, _ = down.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
			go func() { _, _ = io.Copy(up, buffered); _ = up.Close() }()
			_, _ = io.Copy(down, up)
		},
	))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	if cfg == nil {
		srv.Start()
	} else {
		srv.TLS = cfg
		srv.StartTLS()
	}
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u, &connects
}

func through(proxy *url.URL) ProxyFunc {
	return func(*http.Request) (*url.URL, error) { return proxy, nil }
}

// get sends one GET and reports the protocol it was answered in.
func get(t *testing.T, rt http.RoundTripper, rawURL string) (int, error) {
	t.Helper()
	client := &http.Client{Transport: rt, Timeout: 30 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Get(rawURL)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.ProtoMajor, nil
}

// The server is verified against the roots, directly and through an http://
// proxy, and HTTP/2 is still negotiated; without them, or for a server
// another CA issued, the handshake is refused (sc-143993).
func TestProxyTransportWithRoots_VerifiesTheServer(t *testing.T) {
	roots, cfg := privateCA(t, "results CA")
	otherRoots, _ := privateCA(t, "another CA")
	srv := serve(t, cfg, func(http.ResponseWriter, *http.Request) {})
	proxy, connects := tunnelProxy(t, nil)

	for name, via := range map[string]*url.URL{"direct": nil, "through a proxy": proxy} {
		if proto, err := get(
			t,
			ProxyTransportWithRoots(through(via), roots),
			srv.URL,
		); err != nil ||
			proto != 2 {
			t.Errorf("%s: HTTP/%d, %v; want the server reached over HTTP/2", name, proto, err)
		}
		for what, pool := range map[string]*x509.CertPool{
			"the system store": nil, "another CA": otherRoots,
		} {
			_, err := get(t, ProxyTransportWithRoots(through(via), pool), srv.URL)
			var refused *tls.CertificateVerificationError
			if !errors.As(err, &refused) {
				t.Errorf("%s against %s: %v, want the certificate refused", name, what, err)
			}
		}
	}
	if n := connects.Load(); n != 3 {
		t.Errorf("the proxy carried %d tunnels, want 3", n)
	}
}

// The roots are for the server: an https:// proxy the same CA issued a
// certificate for is refused before the CONNECT - and the credentials in it -
// is sent. Go's transport alone would have trusted it.
func TestProxyTransportWithRoots_DoesNotVouchForAnHTTPSProxy(t *testing.T) {
	roots, cfg := privateCA(t, "results CA")
	srv := serve(t, cfg.Clone(), func(http.ResponseWriter, *http.Request) {})
	proxy, connects := tunnelProxy(t, cfg.Clone())

	_, err := get(t, ProxyTransportWithRoots(through(proxy), roots), srv.URL)
	var refused *tls.CertificateVerificationError
	if !errors.As(err, &refused) {
		t.Errorf("%v, want the proxy's certificate refused", err)
	}
	if n := connects.Load(); n != 0 {
		t.Errorf("%d CONNECT requests reached the untrusted proxy", n)
	}
}

// Behind an https:// proxy the system does trust, the server is verified
// against the roots. The proxy's CA stands in for a system one here, since a
// test cannot install one.
func TestProxyTransportWithRoots_VerifiesTheServerBehindAnHTTPSProxy(t *testing.T) {
	roots, cfg := privateCA(t, "results CA")
	otherRoots, _ := privateCA(t, "another CA")
	proxyRoots, proxyCfg := privateCA(t, "proxy CA")
	srv := serve(t, cfg, func(http.ResponseWriter, *http.Request) {})
	proxy, connects := tunnelProxy(t, proxyCfg)
	transport := func(pool *x509.CertPool) http.RoundTripper {
		rt := ProxyTransportWithRoots(through(proxy), pool).(*rootsTransport)
		rt.viaTLSProxy.DialTLSContext = (&tls.Dialer{
			Config: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: proxyRoots},
		}).DialContext
		return rt
	}

	if proto, err := get(t, transport(roots), srv.URL); err != nil || proto != 2 {
		t.Errorf("HTTP/%d, %v; want the server reached over HTTP/2", proto, err)
	}
	_, err := get(t, transport(otherRoots), srv.URL)
	var refused *tls.CertificateVerificationError
	if !errors.As(err, &refused) {
		t.Errorf("a server the roots do not cover: %v, want it refused", err)
	}
	if n := connects.Load(); n != 2 {
		t.Errorf("the proxy carried %d tunnels, want 2", n)
	}
}

// http.Client.CloseIdleConnections reaches the connections underneath: a
// proxy_url the twin changes relies on it (sc-132991).
func TestProxyTransportWithRoots_ClosesIdleConnections(t *testing.T) {
	roots, cfg := privateCA(t, "results CA")
	srv := serve(t, cfg, func(http.ResponseWriter, *http.Request) {})
	client := &http.Client{
		Transport: ProxyTransportWithRoots(through(nil), roots),
		Timeout:   30 * time.Second,
	}
	defer client.CloseIdleConnections()
	reused := func() bool {
		t.Helper()
		var got httptrace.GotConnInfo
		req, err := http.NewRequestWithContext(
			httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) { got = info },
			}), http.MethodGet, srv.URL, nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return got.Reused
	}
	if reused() {
		t.Error("the first request reused a connection")
	}
	if !reused() {
		t.Error("the second request did not reuse the idle connection")
	}
	client.CloseIdleConnections()
	if reused() {
		t.Error("a request after CloseIdleConnections reused the old connection")
	}
}

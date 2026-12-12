package mihomo

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/config"
)

func TestDownloadProbe_IsolatedRoutesAndProviderCache(t *testing.T) {
	binary, err := exec.LookPath("mihomo")
	if err != nil {
		t.Skip("mihomo is required for isolated core integration")
	}
	body := bytes.Repeat([]byte{1}, 4096)
	tlsServer, pool := downloadProbeTLSServer(t, body)
	first := make(chan string, 1)
	second := make(chan string, 1)
	hopSeen := make(chan string, 1)
	staticProxy := downloadProbeForwarder(t, tlsServer.Listener.Addr().String(), first)
	providerProxy := downloadProbeForwarder(t, tlsServer.Listener.Addr().String(), second)
	hopProxy := downloadProbeForwarder(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(staticProxy)), hopSeen)
	activeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/proxies/chain" {
			_, _ = io.WriteString(w, `{"type":"Selector","now":"hop-b","all":["hop-a","hop-b"]}`)
			return
		}
		t.Errorf("unexpected active controller request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(activeServer.Close)

	dir := t.TempDir()
	paths := config.Paths{
		ConfigDir: dir, ConfigFile: filepath.Join(dir, "config.yaml"),
		MihomoBin: binary, APIAddr: activeServer.URL,
	}
	content := []byte(fmt.Sprintf(`
mode: direct
port: 1
external-controller: %s
external-controller-unix: %s
tun:
  enable: true
rules:
  - MATCH,DIRECT
proxy-providers:
  provider:
    type: http
    url: %s/provider
    path: cached.yaml
  missing-provider:
    type: http
    url: %s/missing
proxy-groups:
  - name: selected
    type: select
    use: [provider, missing-provider]
  - name: chain
    type: select
    proxies: [hop-a, hop-b]
  - name: dynamic-chain
    type: url-test
    url: %s/health
    proxies: [hop-a, hop-b]
proxies:
  - name: "static/node"
    type: http
    server: 127.0.0.1
    port: %d
  - name: direct-alias
    type: direct
  - name: hop-a
    type: reject
  - name: hop-b
    type: http
    server: 127.0.0.1
    port: %d
  - name: "chained/node"
    type: http
    server: 127.0.0.1
    port: %d
    dialer-proxy: chain
  - name: "dynamic/node"
    type: http
    server: 127.0.0.1
    port: %d
    dialer-proxy: dynamic-chain
`, activeServer.Listener.Addr(), filepath.Join(dir, "active.sock"), activeServer.URL, activeServer.URL, activeServer.URL, staticProxy, hopProxy, staticProxy, staticProxy))
	cached := []byte(fmt.Sprintf(`proxies:
  - name: "cached/node"
    type: http
    server: 127.0.0.1
    port: %d
`, providerProxy))
	if err := os.WriteFile(paths.ConfigFile, content, 0o600); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(dir, "cached.yaml")
	if err := os.WriteFile(cache, cached, 0o600); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(dir, "mihomo-override.sock")
	postUp := filepath.Join(dir, "post-up")
	t.Setenv("CLASH_OVERRIDE_EXTERNAL_CONTROLLER_UNIX", override)
	t.Setenv("CLASH_POST_UP", "touch "+postUp)

	probe, err := newDownloadProbe(context.Background(), paths)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(probe.Close)
	probe.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}
	if _, err := probe.Measure(context.Background(), "direct-alias", int64(len(body))); !errors.Is(err, ErrNodeNotTestable) {
		t.Fatalf("direct alias error = %v", err)
	}
	for _, target := range []struct {
		name string
		seen chan string
	}{
		{"static/node", first},
		{"cached/node", second},
		{"chained/node", first},
	} {
		rate, err := probe.Measure(context.Background(), target.name, int64(len(body)))
		if err != nil || rate <= 0 {
			t.Fatalf("%s rate = %v, error = %v", target.name, rate, err)
		}
		select {
		case host := <-target.seen:
			if host != "speed.cloudflare.com:443" {
				t.Fatalf("outbound destination = %q", host)
			}
		default:
			t.Fatalf("download did not pass through %s", target.name)
		}
	}
	select {
	case addr := <-hopSeen:
		want := net.JoinHostPort("127.0.0.1", strconv.Itoa(staticProxy))
		if addr != want {
			t.Fatalf("dialer proxy destination = %s, want %s", addr, want)
		}
	default:
		t.Fatal("chained node bypassed the selected dialer proxy")
	}
	if rate, err := probe.Measure(context.Background(), "dynamic/node", int64(len(body))); err == nil || rate != 0 {
		t.Fatalf("dynamic chain produced rate = %v, error = %v", rate, err)
	}
	for path, before := range map[string][]byte{paths.ConfigFile: content, cache: cached} {
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, before) {
			t.Fatalf("source changed at %s, error = %v", path, err)
		}
	}
	for _, path := range []string{override, postUp, filepath.Join(dir, "active.sock")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected file at %s, stat = %v", path, err)
		}
	}
	probe.Close()
	if _, err := os.Stat(probe.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated directory remained after close, stat = %v", err)
	}
	select {
	case <-probe.process.Done():
	default:
		t.Fatal("isolated process still running after close")
	}
}

func TestDownloadProbe_CanceledStartupCleansTemporaryDirectory(t *testing.T) {
	dir := t.TempDir()
	temp := filepath.Join(dir, "probe")
	if err := os.Mkdir(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", temp)
	binary, configFile := filepath.Join(dir, "mihomo"), filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFile, []byte("proxies: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	probe, err := newDownloadProbe(ctx, config.Paths{MihomoBin: binary, ConfigDir: dir, ConfigFile: configFile})
	if !errors.Is(err, context.DeadlineExceeded) || probe != nil {
		t.Fatalf("canceled startup returned probe = %v, error = %v", probe, err)
	}
	files, err := os.ReadDir(temp)
	if err != nil || len(files) != 0 {
		t.Fatalf("temporary files after canceled startup = %v, error = %v", files, err)
	}
}

func downloadProbeTLSServer(t *testing.T, body []byte) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "speed.cloudflare.com"},
		DNSNames: []string{"speed.cloudflare.com"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/__down" || r.URL.Query().Get("bytes") != fmt.Sprint(len(body)) || r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("unexpected download request %s, encoding = %q", r.URL, r.Header.Get("Accept-Encoding"))
		}
		_, _ = w.Write(body)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, pool
}

func downloadProbeForwarder(t *testing.T, target string, seen chan<- string) int {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("outbound method = %q", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		select {
		case seen <- r.Host:
		default:
			t.Errorf("outbound received another connection for %s", r.Host)
		}
		remote, err := net.DialTimeout("tcp", target, time.Second)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer remote.Close()
		incoming, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer incoming.Close()
		_, _ = buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = buffered.Flush()
		go func() {
			_, _ = io.Copy(remote, buffered)
			_ = remote.Close()
		}()
		_, _ = io.Copy(incoming, remote)
	}))
	t.Cleanup(server.Close)
	return server.Listener.Addr().(*net.TCPAddr).Port
}

func TestMeasureDownload_ValidatesEntireResponse(t *testing.T) {
	for _, test := range []struct {
		name     string
		body     string
		length   int64
		status   int
		encoding string
		valid    bool
	}{
		{"complete with length", "abcdefgh", 8, http.StatusOK, "", true},
		{"complete streamed", "abcdefgh", -1, http.StatusOK, "", true},
		{"partial body", "abc", 8, http.StatusOK, "", false},
		{"wrong length", "abc", 3, http.StatusOK, "", false},
		{"oversized streamed", "abcdefghi", -1, http.StatusOK, "", false},
		{"partial status", "abcdefgh", 8, http.StatusPartialContent, "", false},
		{"redirect status", "abcdefgh", 8, http.StatusFound, "", false},
		{"encoded response", "abcdefgh", 8, http.StatusOK, "gzip", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &http.Client{
				Transport: downloadProbeRoundTripper(func(request *http.Request) (*http.Response, error) {
					if request.URL.String() != downloadProbeURL+"?bytes=8" {
						t.Fatalf("request URL = %s", request.URL)
					}
					return &http.Response{
						StatusCode: test.status, ContentLength: test.length,
						Header: http.Header{"Content-Encoding": []string{test.encoding}},
						Body:   io.NopCloser(strings.NewReader(test.body)),
					}, nil
				}),
			}
			rate, err := measureDownload(context.Background(), client, 8)
			if test.valid {
				if err != nil || rate <= 0 {
					t.Fatalf("rate = %v, error = %v", rate, err)
				}
			} else if err == nil || rate != 0 {
				t.Fatalf("invalid response produced rate = %v, error = %v", rate, err)
			}
		})
	}
}

func TestMeasureDownload_CancellationWhileReadingBody(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "8")
		_, _ = io.WriteString(w, "abc")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	origin, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: downloadProbeRoundTripper(func(request *http.Request) (*http.Response, error) {
			request = request.Clone(request.Context())
			request.URL.Scheme, request.URL.Host = origin.Scheme, origin.Host
			return server.Client().Transport.RoundTrip(request)
		}),
	}
	go func() {
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
		}
	}()
	rate, err := measureDownload(ctx, client, 8)
	if !errors.Is(err, context.Canceled) || rate != 0 {
		t.Fatalf("canceled response produced rate = %v, error = %v", rate, err)
	}
}

type downloadProbeRoundTripper func(*http.Request) (*http.Response, error)

func (f downloadProbeRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTestSelfSignedCert(t *testing.T, dir string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "qnap.sc.verdantflare.ai"},
		DNSNames:     []string{"qnap.sc.verdantflare.ai", "*.sc.verdantflare.ai"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}

func TestHTTPSGatewayReverseProxyHTTP2AndHeaders(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend-Proto", r.Header.Get("X-Forwarded-Proto"))
		w.Header().Set("X-Backend-Host", r.Host)
		_, _ = w.Write([]byte("qnap-ok"))
	}))
	defer backend.Close()

	certPath, keyPath := writeTestSelfSignedCert(t, t.TempDir())
	tlsCfg := newHotReloadTLSConfig(certPath, keyPath)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr := NewProxyManager(nil, nil, 1, ctx)
	proxy := &TCPProxyService{
		ID:         "test-https",
		Name:       "qnap-https",
		TargetAddr: backend.Listener.Addr().String(),
		Listener:   ln,
		ctx:        ctx,
		cancel:     cancel,
	}
	go mgr.runHTTPSProxy(proxy, tlsCfg)

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
				ServerName:         "qnap.sc.verdantflare.ai",
			},
		},
	}

	req, _ := http.NewRequest("GET", "https://"+ln.Addr().String()+"/cgi-bin/", nil)
	req.Host = "qnap.sc.verdantflare.ai"
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET via HTTPS gateway: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "qnap-ok" {
		t.Fatalf("expected body 'qnap-ok', got %q", string(body))
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("expected HTTP/2 negotiation, got %s", resp.Proto)
	}
	if resp.Header.Get("X-Backend-Proto") != "https" {
		t.Fatalf("expected X-Forwarded-Proto=https, got %q", resp.Header.Get("X-Backend-Proto"))
	}
	if resp.Header.Get("X-Backend-Host") != "qnap.sc.verdantflare.ai" {
		t.Fatalf("expected preserved Host qnap.sc.verdantflare.ai, got %q", resp.Header.Get("X-Backend-Host"))
	}

	// 模拟浏览器 HTTP/2 Connection Coalescing：复用 SNI=qnap.sc.verdantflare.ai 连接请求另一域名，必须返回 421
	coalescedReq, _ := http.NewRequest("GET", "https://"+ln.Addr().String()+"/", nil)
	coalescedReq.Host = "plex.sc.verdantflare.ai"
	coalescedResp, err := client.Do(coalescedReq)
	if err != nil {
		t.Fatalf("coalesced GET via HTTPS gateway: %v", err)
	}
	defer coalescedResp.Body.Close()
	if coalescedResp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("expected 421 Misdirected Request for coalesced host, got %d", coalescedResp.StatusCode)
	}
}

package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/libdns/cloudflare"

	"github.com/open-beagle/awecloud-signaling-server/internal/common/logger"
)

// isHTTPSProxyService 判断代理服务是否启用内置 HTTPS Gateway（名称以 -https 结尾）
func isHTTPSProxyService(name string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), "-https")
}

// httpsGatewayTLSProvider 为 ProxyManager 提供共享的 TLS 证书配置（支持 certmagic Cloudflare DNS-01 与本地证书文件热加载）
type httpsGatewayTLSProvider struct {
	mu          sync.Mutex
	initialized bool
	tlsConfig   *tls.Config
	mode        string
}

func (p *httpsGatewayTLSProvider) getTLSConfig(ctx context.Context) (*tls.Config, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.initialized {
		return p.tlsConfig, p.mode
	}
	p.initialized = true

	cfToken := strings.TrimSpace(os.Getenv("SIGNAL_ACME_CF_TOKEN"))
	domainsRaw := strings.TrimSpace(os.Getenv("SIGNAL_ACME_DOMAINS"))
	if cfToken != "" && domainsRaw != "" {
		domains := parseACMEDomains(domainsRaw)
		if len(domains) > 0 {
			tlsCfg, err := initCertMagicCloudflareTLS(ctx, cfToken, domains)
			if err != nil {
				logger.Errorf("[HTTPS-Gateway] 初始化 certmagic Cloudflare DNS-01 失败: %v", err)
			} else {
				p.tlsConfig = tlsCfg
				p.mode = "certmagic-cloudflare"
				return p.tlsConfig, p.mode
			}
		}
	}

	certPath := strings.TrimSpace(os.Getenv("SIGNAL_PROXY_TLS_CERT"))
	keyPath := strings.TrimSpace(os.Getenv("SIGNAL_PROXY_TLS_KEY"))
	if certPath == "" {
		certPath = defaultLocalCertPath("tls.crt")
	}
	if keyPath == "" {
		keyPath = defaultLocalCertPath("tls.key")
	}
	if fileNonEmpty(certPath) && fileNonEmpty(keyPath) {
		p.tlsConfig = newHotReloadTLSConfig(certPath, keyPath)
		p.mode = "local-file"
		logger.Infof("[HTTPS-Gateway] 已启用本地证书热加载模式: cert=%s", certPath)
		return p.tlsConfig, p.mode
	}

	return nil, ""
}

func parseACMEDomains(raw string) []string {
	parts := strings.Split(raw, ",")
	seen := make(map[string]bool)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(part), "."))
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

func defaultLocalCertPath(filename string) string {
	stateDir := strings.TrimSpace(os.Getenv("SIGNAL_STATE_DIR"))
	if stateDir != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(stateDir)), "certs", filename)
	}
	return filepath.Join("/app/data/certs", filename)
}

func defaultACMEStorageDir() string {
	if custom := strings.TrimSpace(os.Getenv("SIGNAL_ACME_STORAGE_DIR")); custom != "" {
		return custom
	}
	stateDir := strings.TrimSpace(os.Getenv("SIGNAL_STATE_DIR"))
	if stateDir != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(stateDir)), "certs", "certmagic")
	}
	return "/app/data/certs/certmagic"
}

func fileNonEmpty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() > 0
}

func initCertMagicCloudflareTLS(ctx context.Context, cfToken string, domains []string) (*tls.Config, error) {
	storageDir := defaultACMEStorageDir()
	if err := os.MkdirAll(storageDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建 certmagic 存储目录失败 (%s): %w", storageDir, err)
	}

	storage := &certmagic.FileStorage{Path: storageDir}
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(cert certmagic.Certificate) (*certmagic.Config, error) {
			return certmagic.NewDefault(), nil
		},
	})
	cfg := certmagic.New(cache, certmagic.Config{
		Storage: storage,
	})

	email := strings.TrimSpace(os.Getenv("SIGNAL_ACME_EMAIL"))
	issuer := certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{
		CA:     certmagic.LetsEncryptProductionCA,
		Email:  email,
		Agreed: true,
		DNS01Solver: &certmagic.DNS01Solver{
			DNSManager: certmagic.DNSManager{
				DNSProvider: &cloudflare.Provider{
					APIToken: cfToken,
				},
			},
		},
	})
	cfg.Issuers = []certmagic.Issuer{issuer}

	if err := cfg.ManageAsync(ctx, domains); err != nil {
		return nil, fmt.Errorf("certmagic ManageAsync 失败: %w", err)
	}

	tlsCfg := cfg.TLSConfig()
	tlsCfg.MinVersion = tls.VersionTLS12
	tlsCfg.NextProtos = []string{"h2", "http/1.1", "acme-tls/1"}
	logger.Infof("[HTTPS-Gateway] certmagic Cloudflare DNS-01 已启动: domains=%v storage=%s", domains, storageDir)
	return tlsCfg, nil
}

func newHotReloadTLSConfig(certPath, keyPath string) *tls.Config {
	var mu sync.RWMutex
	var cached *tls.Certificate
	var lastCertMod, lastKeyMod time.Time

	loadIfNeeded := func() (*tls.Certificate, error) {
		cInfo, err := os.Stat(certPath)
		if err != nil {
			return nil, err
		}
		kInfo, err := os.Stat(keyPath)
		if err != nil {
			return nil, err
		}

		mu.RLock()
		if cached != nil && cInfo.ModTime().Equal(lastCertMod) && kInfo.ModTime().Equal(lastKeyMod) {
			cert := cached
			mu.RUnlock()
			return cert, nil
		}
		mu.RUnlock()

		pair, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, err
		}

		mu.Lock()
		cached = &pair
		lastCertMod = cInfo.ModTime()
		lastKeyMod = kInfo.ModTime()
		mu.Unlock()
		return &pair, nil
	}

	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return loadIfNeeded()
		},
	}
}

func buildHTTPSReverseProxy(targetAddr string) (*httputil.ReverseProxy, error) {
	rawTarget := strings.TrimSpace(targetAddr)
	if rawTarget == "" {
		return nil, fmt.Errorf("空的反代目标地址")
	}
	if !strings.Contains(rawTarget, "://") {
		rawTarget = "http://" + rawTarget
	}
	targetURL, err := url.Parse(rawTarget)
	if err != nil {
		return nil, fmt.Errorf("解析反代目标失败 (%s): %w", rawTarget, err)
	}

	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // 内网自签 HTTPS 后端兼容
		},
	}

	rp := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
			if host, _, err := net.SplitHostPort(pr.In.RemoteAddr); err == nil && host != "" {
				pr.Out.Header.Set("X-Real-IP", host)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			logger.Warnf("[HTTPS-Gateway] 反代转发失败 (%s %s -> %s): %v", r.Method, r.URL.Path, targetURL.Host, err)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
		},
	}
	return rp, nil
}

func normalizeRequestHost(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
}

// runHTTPSProxy 使用 Go 标准库 http.Server + httputil.ReverseProxy + crypto/tls 运行内置 HTTPS Gateway
func (m *ProxyManager) runHTTPSProxy(proxy *TCPProxyService, tlsConfig *tls.Config) {
	rp, err := buildHTTPSReverseProxy(proxy.TargetAddr)
	if err != nil {
		logger.Errorf("[HTTPS-Gateway] 构建反代失败 (%s -> %s): %v", proxy.Name, proxy.TargetAddr, err)
		return
	}

	// RFC 9113 §9.1.2: 单入口 SNI 分流配合通配证书与 HTTP/2 时，浏览器可能触发 Connection Coalescing
	// 把其他域名的请求复用到当前连接。若请求 Host 与握手 SNI 不一致，返回 421 Misdirected Request，
	// 强制浏览器使用真实 SNI 建立独立 TLS 连接，彻底防止跨域名串台。
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && r.TLS.ServerName != "" {
			sni := normalizeRequestHost(r.TLS.ServerName)
			reqHost := normalizeRequestHost(r.Host)
			if sni != "" && reqHost != "" && sni != reqHost {
				logger.Infof("[HTTPS-Gateway] 拦截跨域名 HTTP/2 连接合并，返回 421: sni=%s host=%s service=%s", sni, reqHost, proxy.Name)
				http.Error(w, "Misdirected Request", http.StatusMisdirectedRequest)
				return
			}
		}
		rp.ServeHTTP(w, r)
	})

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		TLSConfig:         tlsConfig,
	}

	go func() {
		<-proxy.ctx.Done()
		_ = srv.Close()
	}()

	tlsListener := tls.NewListener(proxy.Listener, tlsConfig)
	if err := srv.Serve(tlsListener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		select {
		case <-proxy.ctx.Done():
		default:
			logger.Errorf("[HTTPS-Gateway] 服务异常退出 (%s): %v", proxy.Name, err)
		}
	}
}

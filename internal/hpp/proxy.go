package hpp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ProxyMode string

const (
	ProxySystem ProxyMode = "system"
	ProxyCustom ProxyMode = "custom"
	ProxyOff    ProxyMode = "off"
)

type ProxyConfig struct {
	Mode ProxyMode `json:"mode"`
	URL  string    `json:"url"`
}

type proxyState struct {
	mu     sync.RWMutex
	config ProxyConfig
	path   string
}

var (
	proxySettings = &proxyState{config: ProxyConfig{Mode: ProxySystem}}
	proxyGen      atomic.Uint64
)

func parseProxyMode(raw string) (ProxyMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "system", "auto", "":
		return ProxySystem, nil
	case "custom", "manual":
		return ProxyCustom, nil
	case "off", "none", "direct":
		return ProxyOff, nil
	}
	return "", errors.New("代理模式无效")
}

func NormalizeProxy(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("请填写代理地址（例：http://127.0.0.1:7897）")
	}
	if hasControlChars(raw) {
		return "", errors.New("代理地址含控制字符")
	}
	withScheme := raw
	if !strings.Contains(raw, "://") {
		withScheme = "http://" + raw
	}
	u, err := url.Parse(withScheme)
	if err != nil {
		return "", errors.New("代理地址格式无效")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h" && scheme != "socks4" && scheme != "socks4a" {
		return "", errors.New("代理协议只支持 http / https / socks5 / socks4")
	}
	if u.Hostname() == "" {
		return "", errors.New("代理地址缺少主机名")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("代理地址不要带路径、参数或片段")
	}
	if u.Port() == "0" {
		return "", errors.New("代理端口应为 1–65535")
	}
	if u.User != nil {
		if u.User.Username() == "" {
			if _, hasPass := u.User.Password(); hasPass {
				return "", errors.New("代理认证缺少用户名")
			}
		}
	}
	host := u.Hostname()
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	auth := ""
	if u.User != nil {
		user := u.User.Username()
		if pass, has := u.User.Password(); has {
			auth = url.QueryEscape(user) + ":" + url.QueryEscape(pass) + "@"
		} else if user != "" {
			auth = url.QueryEscape(user) + "@"
		}
	}
	port := ""
	if p := u.Port(); p != "" {
		port = ":" + p
	}
	normalized := fmt.Sprintf("%s://%s%s%s", scheme, auth, host, port)
	if _, err := url.Parse(normalized); err != nil {
		return "", errors.New("代理配置无效（已隐藏原始值）")
	}
	return normalized, nil
}

func decodeProxyConfig(text string) ProxyConfig {
	var raw map[string]any
	if err := jsonUnmarshal(text, &raw); err != nil {
		return ProxyConfig{Mode: ProxySystem}
	}
	modeRaw, _ := raw["mode"].(string)
	mode, err := parseProxyMode(modeRaw)
	if err != nil {
		return ProxyConfig{Mode: ProxySystem}
	}
	urlRaw, _ := raw["url"].(string)
	normalized, err := NormalizeProxy(urlRaw)
	if err != nil {
		normalized = ""
	}
	if mode == ProxyCustom && normalized == "" {
		return ProxyConfig{Mode: ProxySystem}
	}
	return ProxyConfig{Mode: mode, URL: normalized}
}

func BindProxy(dir string) {
	path := filepath.Join(dir, "proxy.json")
	proxySettings.mu.Lock()
	defer proxySettings.mu.Unlock()
	proxySettings.path = path
	if raw, err := os.ReadFile(path); err == nil {
		proxySettings.config = decodeProxyConfig(string(raw))
	} else {
		proxySettings.config = ProxyConfig{Mode: ProxySystem}
	}
}

func ProxySnapshot() ProxyConfig {
	proxySettings.mu.RLock()
	defer proxySettings.mu.RUnlock()
	return proxySettings.config
}

func ProxyGeneration() uint64 {
	return proxyGen.Load()
}

func SetProxy(mode, proxyURL string) (map[string]any, error) {
	m, err := parseProxyMode(mode)
	if err != nil {
		return nil, err
	}
	var normalized string
	if m == ProxyCustom || strings.TrimSpace(proxyURL) != "" {
		normalized, err = NormalizeProxy(proxyURL)
		if err != nil {
			return nil, err
		}
	} else {
		normalized = ProxySnapshot().URL
	}
	proxySettings.mu.Lock()
	defer proxySettings.mu.Unlock()
	if proxySettings.path == "" {
		return nil, errors.New("代理设置尚未初始化")
	}
	previous := proxySettings.config
	next := ProxyConfig{Mode: m, URL: normalized}
	raw, _ := jsonMarshal(map[string]string{"mode": string(m), "url": normalized})
	if err := writePrivateAtomic(proxySettings.path, raw); err != nil {
		proxySettings.config = previous
		return nil, errors.New("代理设置保存失败，已保留原设置")
	}
	proxySettings.config = next
	if previous != next {
		proxyGen.Add(1)
	}
	return map[string]any{"mode": string(m), "url": normalized}, nil
}

func GetProxy() map[string]any {
	cfg := ProxySnapshot()
	return map[string]any{"mode": string(cfg.Mode), "url": cfg.URL}
}

func writePrivateAtomic(path string, text []byte) error {
	temp := fmt.Sprintf("%s.json.%d.tmp", path, nowMS())
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(text); err != nil {
		f.Close()
		os.Remove(temp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(temp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		os.Remove(temp)
		return err
	}
	return nil
}

func configuredProxyURL(cfg ProxyConfig) *url.URL {
	var raw string
	switch cfg.Mode {
	case ProxyOff:
		return nil
	case ProxyCustom:
		raw = cfg.URL
	case ProxySystem:
		raw = strings.TrimSpace(os.Getenv("HGHUB_PROXY"))
		if raw == "" {
			raw = platformProxy()
		}
		if raw == "" {
			for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
				if v := strings.TrimSpace(os.Getenv(key)); v != "" {
					raw = v
					break
				}
			}
		}
	}
	if raw == "" {
		return nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	return u
}

func platformProxy() string {
	if raw := os.Getenv("HTTP_PROXY"); raw != "" {
		return raw
	}
	return ""
}

func configuredProxyHosts(cfg ProxyConfig) map[string]bool {
	hosts := map[string]bool{}
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		if u, err := url.Parse(raw); err == nil {
			hosts[strings.ToLower(strings.Trim(u.Hostname(), "[]"))] = true
		}
	}
	switch cfg.Mode {
	case ProxyOff:
	case ProxyCustom:
		add(cfg.URL)
	case ProxySystem:
		if v := os.Getenv("HGHUB_PROXY"); v != "" {
			add(v)
		}
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			if v := os.Getenv(key); v != "" {
				add(v)
			}
		}
	}
	return hosts
}

type proxyDialContextKey struct{}

func NewHTTPTransport(strict bool) *http.Client {
	cfg := ProxySnapshot()
	proxyURL := configuredProxyURL(cfg)
	proxyHosts := configuredProxyHosts(cfg)
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		DisableCompression:  false,
	}
	if proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		// The proxy itself is user configured and may be a LAN/loopback address.
		if proxyHosts[strings.ToLower(host)] {
			return dialer.DialContext(ctx, network, addr)
		}
		if ip := net.ParseIP(host); ip != nil {
			if strict && proxyURL == nil && !allowedIP(ip) {
				return nil, errors.New("禁止访问普通内网、回环或保留地址（仅放行 FakeIP 198.18.0.0/15）")
			}
			return dialer.DialContext(ctx, network, addr)
		}
		resolveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		addrs, err := ResolveHost(resolveCtx, host, strict && proxyURL == nil)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, a := range addrs {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(a.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = errors.New("连接失败")
		}
		return nil, lastErr
	}
	return &http.Client{Transport: transport}
}

func ProbeProxy(mode, proxyURL, target string) (map[string]any, error) {
	m, err := parseProxyMode(mode)
	if err != nil {
		return nil, err
	}
	cfg := ProxyConfig{Mode: m}
	if m == ProxyCustom {
		normalized, err := NormalizeProxy(proxyURL)
		if err != nil {
			return nil, err
		}
		cfg.URL = normalized
	}
	strict := StrictSecurity()
	u, err := ParseTargetWithMode(target, strict)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	result := map[string]any{"ok": false}
	client := &http.Client{
		Transport: func() http.RoundTripper {
			proxy := configuredProxyURL(cfg)
			dialer := &net.Dialer{Timeout: 8 * time.Second}
			tr := &http.Transport{
				TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
				DisableKeepAlives: true,
			}
			if proxy != nil {
				tr.Proxy = http.ProxyURL(proxy)
			}
			tr.DialContext = dialer.DialContext
			return tr
		}(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 12 * time.Second,
	}
	current := u
	var lastErr string
	for hop := 0; hop <= 5; hop++ {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, current.String(), nil)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = connectionError(err)
			break
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && hop < 5 {
			loc := resp.Header.Get("Location")
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if loc == "" {
				lastErr = "重定向缺少 Location"
				break
			}
			next, err := RedirectTargetWithMode(current, loc, strict)
			if err != nil {
				lastErr = err.Error()
				break
			}
			current = next
			continue
		}
		ok := resp.StatusCode >= 200 && resp.StatusCode < 300
		result["ok"] = ok
		result["status"] = resp.StatusCode
		if ok {
			result["error"] = ""
		} else {
			result["error"] = fmt.Sprintf("已连接，服务器返回 HTTP %d", resp.StatusCode)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		result["ms"] = time.Since(started).Milliseconds()
		return result, nil
	}
	if lastErr == "" {
		lastErr = "连接测试超时（12 秒）"
	}
	result["ok"] = false
	result["error"] = lastErr
	result["ms"] = time.Since(started).Milliseconds()
	return result, nil
}

func connectionError(err error) string {
	if err == nil {
		return "HTTP 请求失败"
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return "连接超时，请检查代理与网络"
	}
	msg := err.Error()
	if strings.Contains(msg, "connect") || strings.Contains(msg, "refused") || strings.Contains(msg, "no such host") {
		return "无法连接代理或目标服务器，请检查地址、认证与网络"
	}
	return "HTTP 请求失败"
}

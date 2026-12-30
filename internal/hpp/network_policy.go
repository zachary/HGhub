package hpp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

var (
	strictMode     atomic.Bool
	securityFileMu = make(chan struct{}, 1)
	securityPath   string
)

func init() {
	strictMode.Store(true)
}

func ParseStrictOverride(args []string, envVal string) *bool {
	var out *bool
	switch strings.ToLower(strings.TrimSpace(envVal)) {
	case "0", "false", "off", "no":
		v := false
		out = &v
	case "1", "true", "on", "yes":
		v := true
		out = &v
	}
	for _, arg := range args {
		switch strings.TrimSpace(arg) {
		case "--no-strict", "--no-strict-security", "--relaxed", "--relaxed-security":
			v := false
			out = &v
		case "--strict", "--strict-security":
			v := true
			out = &v
		}
	}
	return out
}

func cliStrictOverride() *bool {
	return ParseStrictOverride(os.Args, os.Getenv("HGHUB_STRICT"))
}

func StrictSecurity() bool {
	return strictMode.Load()
}

func BindSecurity(dir string) {
	path := filepath.Join(dir, "security.json")
	if cliStrictOverride() == nil {
		if raw, err := os.ReadFile(path); err == nil {
			var v struct {
				Strict *bool `json:"strict"`
			}
			if json.Unmarshal(raw, &v) == nil && v.Strict != nil {
				strictMode.Store(*v.Strict)
			}
		}
	}
	securityFileMu <- struct{}{}
	securityPath = path
	<-securityFileMu
}

func SetStrictSecurity(strict bool) error {
	securityFileMu <- struct{}{}
	path := securityPath
	<-securityFileMu
	if path == "" {
		return errors.New("安全设置尚未初始化")
	}
	temp := path + ".tmp"
	raw, _ := json.Marshal(map[string]bool{"strict": strict})
	if err := os.WriteFile(temp, raw, 0o600); err != nil {
		return errors.New("无法保存安全设置，请检查应用数据目录")
	}
	if err := os.Rename(temp, path); err != nil {
		return errors.New("无法保存安全设置，请检查应用数据目录")
	}
	strictMode.Store(strict)
	return nil
}

func isInternalWebviewHost(name string) bool {
	lower := strings.ToLower(strings.TrimRight(name, "."))
	return lower == "tauri.localhost" || lower == "hg.localhost" || lower == "ipc.localhost" || lower == "localhost.hg"
}

func allowedIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		a, b, c := v4[0], v4[1], v4[2]
		if a == 198 && (b == 18 || b == 19) {
			return true
		}
		if a == 0 || a == 10 || a == 127 || a >= 224 {
			return false
		}
		if a == 100 && b >= 64 && b <= 127 {
			return false
		}
		if a == 169 && b == 254 {
			return false
		}
		if a == 172 && b >= 16 && b <= 31 {
			return false
		}
		if a == 192 && b == 168 {
			return false
		}
		if a == 192 && b == 0 && (c == 0 || c == 2) {
			return false
		}
		if a == 192 && b == 88 && c == 99 {
			return false
		}
		if a == 198 && b == 51 && c == 100 {
			return false
		}
		if a == 203 && b == 0 && c == 113 {
			return false
		}
		return true
	}
	if v4 := ip.To16(); v4 != nil && !ip.Equal(net.IPv4bcast) {
		// Handle IPv4-mapped IPv6 written as 16-byte addresses.
		if bytes := []byte(ip); len(bytes) == 16 {
			if bytes[0] == 0 && bytes[1] == 0 && bytes[2] == 0 && bytes[3] == 0 &&
				bytes[4] == 0 && bytes[5] == 0 && bytes[6] == 0 && bytes[7] == 0 &&
				bytes[8] == 0 && bytes[9] == 0 && bytes[10] == 0xff && bytes[11] == 0xff {
				return allowedIP(net.IP(bytes[12:]))
			}
		}
		seg := ip.To16()
		s0 := uint16(seg[0])<<8 | uint16(seg[1])
		s1 := uint16(seg[2])<<8 | uint16(seg[3])
		if s0&0xe000 != 0x2000 {
			return false
		}
		if s0 == 0x2002 {
			return false
		}
		if s0 == 0x2001 && (s1 < 0x0200 || s1 == 0x0db8) {
			return false
		}
		if s0 == 0x3fff && s1 < 0x1000 {
			return false
		}
		return true
	}
	return false
}

func ParseTarget(raw string) (*url.URL, error) {
	return ParseTargetWithMode(raw, StrictSecurity())
}

func ParseTargetWithMode(raw string, strict bool) (*url.URL, error) {
	if hasControlChars(raw) {
		return nil, errors.New("目标地址含控制字符")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, errors.New("目标地址无效")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "https" && scheme != "http") || u.User != nil {
		return nil, errors.New("目标只允许不带认证信息的 HTTP(S) 地址")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("目标缺少主机名")
	}
	if ip := net.ParseIP(host); ip != nil {
		if strict {
			if err := CheckIP(ip); err != nil {
				return nil, err
			}
		}
		return u, nil
	}
	if isInternalWebviewHost(host) {
		return nil, errors.New("禁止访问应用内部协议主机名")
	}
	name := strings.ToLower(strings.TrimRight(host, "."))
	if strict {
		for _, suffix := range []string{"localhost", "local", "internal", "home.arpa"} {
			if name == suffix || strings.HasSuffix(name, "."+suffix) {
				return nil, errors.New("禁止访问本机或内网主机名")
			}
		}
	}
	return u, nil
}

func CheckIP(ip net.IP) error {
	if allowedIP(ip) {
		return nil
	}
	return errors.New("禁止访问普通内网、回环或保留地址（仅放行 FakeIP 198.18.0.0/15）")
}

func checkAddresses(addrs []net.IPAddr, strict bool) error {
	if len(addrs) == 0 {
		return errors.New("目标没有可用的 DNS 地址")
	}
	if strict {
		for _, a := range addrs {
			if err := CheckIP(a.IP); err != nil {
				return err
			}
		}
	}
	return nil
}

func sortIPv6First(addrs []net.IPAddr) {
	// Keep native order while preferring IPv6, mirroring Happy Eyeballs behavior.
	for i := 1; i < len(addrs); i++ {
		cur := addrs[i]
		if cur.IP.To4() != nil {
			continue
		}
		j := i - 1
		for j >= 0 && addrs[j].IP.To4() != nil {
			addrs[j+1] = addrs[j]
			j--
		}
		addrs[j+1] = cur
	}
}

func ResolveHost(ctx context.Context, host string, strict bool) ([]net.IPAddr, error) {
	var addrs []net.IPAddr
	if ip := net.ParseIP(host); ip != nil {
		addrs = []net.IPAddr{{IP: ip}}
	} else {
		resolveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		raw, err := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, errors.New("DNS 解析超时")
			}
			return nil, errors.New("DNS 解析失败")
		}
		addrs = raw
	}
	sortIPv6First(addrs)
	if strict {
		for _, a := range addrs {
			if err := CheckIP(a.IP); err != nil {
				return nil, err
			}
		}
	}
	return addrs, nil
}

func ResolveTarget(ctx context.Context, u *url.URL, strict bool) ([]net.IPAddr, error) {
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("目标缺少主机名")
	}
	if ip := net.ParseIP(host); ip != nil {
		addrs := []net.IPAddr{{IP: ip}}
		if strict {
			if err := CheckIP(ip); err != nil {
				return nil, err
			}
		}
		return addrs, nil
	}
	return ResolveHost(ctx, host, strict)
}

func RedirectTargetWithMode(current *url.URL, location string, strict bool) (*url.URL, error) {
	ref, err := url.Parse(location)
	if err != nil {
		return nil, errors.New("重定向地址无效")
	}
	next := current.ResolveReference(ref)
	if strings.EqualFold(current.Scheme, "https") && !strings.EqualFold(next.Scheme, "https") {
		return nil, errors.New("禁止 HTTPS 降级")
	}
	return ParseTargetWithMode(next.String(), strict)
}

func FormatIPAddrs(addrs []net.IPAddr, port string) []string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, net.JoinHostPort(a.String(), port))
	}
	return out
}

var _ = fmt.Sprintf

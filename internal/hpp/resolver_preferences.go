package hpp

import (
	"encoding/json"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
)

func resolverHostname(raw string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n/\\@?#%*") {
		return "", Invalid("必须提供完整主机名，不能包含地址、端口或通配符")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", Invalid("必须提供完整主机名，不能包含地址、端口或通配符")
		}
	}
	host := raw
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", Invalid("解析器偏好主机名无效")
		}
		host = u.Host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	host = strings.TrimRight(host, ".")
	host = strings.ToLower(host)
	if host == "" || len(host) > 253 {
		return "", Invalid("解析器偏好主机名无效")
	}
	if idx := strings.IndexByte(host, ':'); idx >= 0 {
		if net.ParseIP(raw) == nil {
			return "", Invalid("解析器偏好主机名无效")
		}
	}
	return host, nil
}

type ResolverPreferences struct {
	path string
	mu   sync.Mutex
	data map[string]string
}

func openResolverPreferences(path string) (*ResolverPreferences, error) {
	data := map[string]string{}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, Internal("解析器偏好损坏；原文件已保留")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return &ResolverPreferences{path: path, data: data}, nil
}

func (r *ResolverPreferences) Get() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.data))
	for k, v := range r.data {
		out[k] = v
	}
	return out
}

func (r *ResolverPreferences) Set(host string, pluginID *string) error {
	h, err := resolverHostname(host)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	next := make(map[string]string, len(r.data)+1)
	for k, v := range r.data {
		next[k] = v
	}
	if pluginID != nil {
		next[h] = *pluginID
	} else {
		delete(next, h)
	}
	raw, _ := json.Marshal(next)
	if err := atomicWrite(r.path, raw); err != nil {
		return err
	}
	r.data = next
	return nil
}

func (r *ResolverPreferences) Clear() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := atomicWrite(r.path, []byte("{}")); err != nil {
		return err
	}
	r.data = map[string]string{}
	return nil
}

package hpp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html/charset"
)

type SavedCookie struct {
	Name      string  `json:"name"`
	Value     string  `json:"value"`
	Domain    string  `json:"domain"`
	Path      string  `json:"path"`
	HostOnly  bool    `json:"hostOnly"`
	Secure    bool    `json:"secure"`
	HTTPOnly  bool    `json:"httpOnly"`
	ExpiresAt *uint64 `json:"expiresAt"`
}

type webLoginSession struct {
	Generation string        `json:"generation"`
	Cookies    []SavedCookie `json:"cookies"`
}

type cookieJars struct {
	Ordinary  []SavedCookie              `json:"ordinary"`
	WebLogins map[string]webLoginSession `json:"webLogins"`
}

type cooldownTracker struct {
	mu    sync.Mutex
	hosts map[string]time.Time
}

func newCooldownTracker() *cooldownTracker {
	return &cooldownTracker{hosts: map[string]time.Time{}}
}

func (c *cooldownTracker) check(host string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.hosts[host]
	if !ok {
		return nil
	}
	remaining := time.Until(until)
	if remaining <= 0 {
		delete(c.hosts, host)
		return nil
	}
	secs := uint64(remaining.Seconds())
	if secs < 1 {
		secs = 1
	}
	e := NewError("RATE_LIMITED", "该主机正在冷却")
	e.RetryAfterSec = &secs
	return e
}

func (c *cooldownTracker) set(host string, secs uint64) {
	if secs > 600 {
		secs = 600
	}
	c.mu.Lock()
	c.hosts[host] = time.Now().Add(time.Duration(secs) * time.Second)
	c.mu.Unlock()
}

func (c *cooldownTracker) cooling(host string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.hosts[host]
	return ok && until.After(time.Now())
}

type cachedResponse struct {
	value   Transfer
	expires time.Time
	bytes   int
}

type Network struct {
	meta           Meta
	strictOverride *bool
	jarMu          sync.Mutex
	jar            cookieJars
	jarPath        string
	gate           chan struct{}
	hostGatesMu    sync.Mutex
	hostGates      map[string]chan struct{}
	rateMu         sync.Mutex
	rateTokens     float64
	rateAt         time.Time
	cacheMu        sync.Mutex
	cache          map[string]cachedResponse
	cooldown       *cooldownTracker
	clientMu       sync.Mutex
	clients        map[string]*http.Client
}

func NewNetwork(meta Meta, dir string, strict *bool, cooldown *cooldownTracker) (*Network, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if cooldown == nil {
		cooldown = newCooldownTracker()
	}
	jarPath := filepath.Join(dir, "cookies.json")
	jars := cookieJars{Ordinary: []SavedCookie{}, WebLogins: map[string]webLoginSession{}}
	if raw, err := os.ReadFile(jarPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var diskJar cookieJars
		if json.Unmarshal(raw, &diskJar) == nil && (diskJar.Ordinary != nil || diskJar.WebLogins != nil) {
			if diskJar.WebLogins == nil {
				diskJar.WebLogins = map[string]webLoginSession{}
			}
			jars = diskJar
		} else {
			var ordinary []SavedCookie
			if err := json.Unmarshal(raw, &ordinary); err != nil {
				return nil, Internal("Cookie 存储损坏")
			}
			jars.Ordinary = ordinary
		}
		if jars.Ordinary == nil {
			jars.Ordinary = []SavedCookie{}
		}
		if jars.WebLogins == nil {
			jars.WebLogins = map[string]webLoginSession{}
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return &Network{
		meta:           meta,
		strictOverride: strict,
		jar:            jars,
		jarPath:        jarPath,
		gate:           make(chan struct{}, 6),
		hostGates:      map[string]chan struct{}{},
		rateTokens:     15,
		rateAt:         time.Now(),
		cache:          map[string]cachedResponse{},
		cooldown:       cooldown,
		clients:        map[string]*http.Client{},
	}, nil
}

func (n *Network) Strict() bool {
	if n.strictOverride != nil {
		return *n.strictOverride
	}
	return StrictSecurity()
}

func (n *Network) Target(raw string) (*url.URL, error) {
	if err := ValidateURL(raw, n.meta.AllowInsecureHTTP, false); err != nil {
		return nil, err
	}
	u, err := ParseTargetWithMode(raw, n.Strict())
	if err != nil {
		return nil, NewError("NETWORK", err.Error())
	}
	return u, nil
}

func cookieMatches(c SavedCookie, u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	domain := strings.ToLower(c.Domain)
	domainOK := host == domain || (!c.HostOnly && strings.HasSuffix(host, "."+domain))
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	pathOK := path == c.Path || (strings.HasPrefix(path, c.Path) && (strings.HasSuffix(c.Path, "/") || (len(path) > len(c.Path) && path[len(c.Path)] == '/')))
	return domainOK && pathOK && (!c.Secure || strings.EqualFold(u.Scheme, "https")) && (c.ExpiresAt == nil || *c.ExpiresAt > nowMS())
}

func (n *Network) saveJar(jars cookieJars) error {
	total := len(jars.Ordinary)
	for _, s := range jars.WebLogins {
		total += len(s.Cookies)
	}
	if total > 3000 {
		return Invalid("Cookie 数量超限")
	}
	var raw []byte
	var err error
	if len(jars.WebLogins) == 0 {
		raw, err = json.Marshal(jars.Ordinary)
	} else {
		raw, err = json.Marshal(jars)
	}
	if err != nil {
		return Internal("无法保存 Cookie")
	}
	return atomicWrite(n.jarPath, raw)
}

func parseSavedCookie(u *url.URL, v any) (SavedCookie, error) {
	m := toMap(v)
	if m == nil {
		return SavedCookie{}, Invalid("Cookie 格式无效")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return SavedCookie{}, Invalid("Cookie URL 缺少主机")
	}
	domain := host
	if raw, ok := m["domain"].(string); ok {
		domain = strings.ToLower(strings.TrimLeft(raw, "."))
	}
	if domain != host && !strings.HasSuffix(host, "."+domain) {
		return SavedCookie{}, Invalid("Cookie domain 与 URL 不匹配")
	}
	hostOnly := true
	if raw, ok := m["hostOnly"].(bool); ok {
		hostOnly = raw
	} else if _, hasDomain := m["domain"]; hasDomain {
		hostOnly = false
	}
	if hostOnly && domain != host {
		return SavedCookie{}, Invalid("hostOnly Cookie 必须绑定当前主机")
	}
	name, _ := m["name"].(string)
	value, ok := m["value"].(string)
	if name == "" {
		return SavedCookie{}, Invalid("Cookie 缺少名称")
	}
	if !ok {
		return SavedCookie{}, Invalid("Cookie 缺少值")
	}
	path := "/"
	if p, ok := m["path"].(string); ok {
		path = p
	}
	c := SavedCookie{
		Name: name, Value: value, Domain: domain, Path: path, HostOnly: hostOnly,
		Secure: boolArg(m, "secure", false), HTTPOnly: boolArg(m, "httpOnly", false),
	}
	if raw, ok := m["expiresAt"]; ok && raw != nil {
		f := asFloat(raw)
		if f < 0 {
			return SavedCookie{}, Invalid("Cookie 名称或值无效")
		}
		exp := uint64(f)
		c.ExpiresAt = &exp
	}
	if c.Name == "" || len(c.Name)+len(c.Value) > 16384 ||
		strings.ContainsAny(c.Name, ";= ") || hasControlChars(c.Name) || hasControlChars(c.Value) || strings.Contains(c.Value, ";") {
		return SavedCookie{}, Invalid("Cookie 名称或值无效")
	}
	return c, nil
}

func upsertCookie(jar *[]SavedCookie, c SavedCookie) {
	now := nowMS()
	kept := (*jar)[:0]
	for _, x := range *jar {
		if x.ExpiresAt != nil && *x.ExpiresAt <= now {
			continue
		}
		if x.Name == c.Name && x.Domain == c.Domain && x.Path == c.Path {
			continue
		}
		kept = append(kept, x)
	}
	if c.ExpiresAt == nil || *c.ExpiresAt > now {
		kept = append(kept, c)
	}
	*jar = kept
}

func (n *Network) ReplaceWebLogin(initial, finalURL string, values []any) error {
	start, err := n.Target(initial)
	if err != nil {
		return err
	}
	final, err := n.Target(finalURL)
	if err != nil {
		return err
	}
	startOrigin, _ := originOf(initial)
	finalOrigin, _ := originOf(finalURL)
	if !strings.EqualFold(start.Scheme, "https") || startOrigin != finalOrigin {
		return Invalid("网页登录必须在起始 HTTPS origin 完成")
	}
	if len(values) > 3000 {
		return Invalid("网页登录 Cookie 数量无效")
	}
	cookies := []SavedCookie{}
	for _, value := range values {
		m := toMap(value)
		if m == nil {
			return Invalid("缺少有效的网页登录 Cookie 属性")
		}
		if _, ok := m["hostOnly"].(bool); !ok {
			return Invalid("缺少有效的网页登录 Cookie 属性")
		}
		if _, ok := m["secure"].(bool); !ok {
			return Invalid("缺少有效的网页登录 Cookie 属性")
		}
		if _, ok := m["httpOnly"].(bool); !ok {
			return Invalid("缺少有效的网页登录 Cookie 属性")
		}
		if _, ok := m["domain"].(string); !ok {
			return Invalid("缺少有效的网页登录 Cookie 属性")
		}
		if p, ok := m["path"].(string); !ok || !strings.HasPrefix(p, "/") {
			return Invalid("缺少有效的网页登录 Cookie 属性")
		}
		if exp, ok := m["expiresAt"]; ok && exp != nil {
			if !isNonNegativeInt(exp) {
				return Invalid("缺少有效的网页登录 Cookie 属性")
			}
		}
		c, err := parseSavedCookie(final, value)
		if err != nil {
			return err
		}
		if !cookieMatches(c, final) {
			return Invalid("Cookie 与登录完成地址不匹配")
		}
		upsertCookie(&cookies, c)
	}
	n.jarMu.Lock()
	defer n.jarMu.Unlock()
	next := cloneJars(n.jar)
	if _, ok := next.WebLogins[startOrigin]; !ok && len(next.WebLogins) >= 3000 {
		return Invalid("网页登录站点数量超限")
	}
	next.WebLogins[startOrigin] = webLoginSession{Generation: newUUID(), Cookies: cookies}
	if err := n.saveJar(next); err != nil {
		return err
	}
	n.jar = next
	return nil
}

func cloneJars(j cookieJars) cookieJars {
	out := cookieJars{Ordinary: append([]SavedCookie(nil), j.Ordinary...), WebLogins: map[string]webLoginSession{}}
	for k, s := range j.WebLogins {
		out.WebLogins[k] = webLoginSession{Generation: s.Generation, Cookies: append([]SavedCookie(nil), s.Cookies...)}
	}
	return out
}

func (n *Network) Cookies(op string, p any) (any, error) {
	m := toMap(p)
	if m == nil {
		m = map[string]any{}
	}
	var u *url.URL
	if raw, ok := m["url"].(string); ok && raw != "" {
		var err error
		u, err = n.Target(raw)
		if err != nil {
			return nil, err
		}
	}
	switch op {
	case "get":
		if u == nil {
			return nil, Invalid("缺少 Cookie URL")
		}
		n.jarMu.Lock()
		defer n.jarMu.Unlock()
		out := []any{}
		for _, c := range n.jar.Ordinary {
			if cookieMatches(c, u) {
				out = append(out, c)
			}
		}
		return out, nil
	case "set":
		if u == nil {
			return nil, Invalid("缺少 Cookie URL")
		}
		c, err := parseSavedCookie(u, m["cookie"])
		if err != nil {
			return nil, err
		}
		n.jarMu.Lock()
		defer n.jarMu.Unlock()
		next := cloneJars(n.jar)
		upsertCookie(&next.Ordinary, c)
		if err := n.saveJar(next); err != nil {
			return nil, err
		}
		n.jar = next
		return nil, nil
	case "clear":
		n.jarMu.Lock()
		defer n.jarMu.Unlock()
		next := cloneJars(n.jar)
		kept := next.Ordinary[:0]
		for _, c := range next.Ordinary {
			if u != nil && cookieMatches(c, u) {
				continue
			}
			kept = append(kept, c)
		}
		next.Ordinary = kept
		if u != nil {
			origin, _ := originOf(u.String())
			delete(next.WebLogins, origin)
		} else {
			next.WebLogins = map[string]webLoginSession{}
		}
		if err := n.saveJar(next); err != nil {
			return nil, err
		}
		n.jar = next
		return nil, nil
	default:
		return nil, Invalid("未知 Cookie 操作")
	}
}

func (n *Network) requestCookies(u *url.URL, attach bool) (*string, string) {
	n.jarMu.Lock()
	defer n.jarMu.Unlock()
	origin, _ := originOf(u.String())
	session, has := n.jar.WebLogins[origin]
	var generation *string
	if has {
		g := session.Generation
		generation = &g
	}
	if !attach {
		return generation, ""
	}
	cookies := n.jar.Ordinary
	if has {
		cookies = session.Cookies
	}
	var matched []SavedCookie
	for _, c := range cookies {
		if cookieMatches(c, u) {
			matched = append(matched, c)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool { return len(matched[i].Path) > len(matched[j].Path) })
	parts := make([]string, len(matched))
	for i, c := range matched {
		parts[i] = c.Name + "=" + c.Value
	}
	return generation, strings.Join(parts, "; ")
}

func (n *Network) receiveCookies(u *url.URL, resp *http.Response, sentGeneration *string, store bool) (bool, error) {
	setCookies := resp.Header.Values("Set-Cookie")
	if len(setCookies) == 0 {
		return false, nil
	}
	n.jarMu.Lock()
	defer n.jarMu.Unlock()
	origin, _ := originOf(u.String())
	current, hasCurrent := n.jar.WebLogins[origin]
	var currentGeneration *string
	if hasCurrent {
		g := current.Generation
		currentGeneration = &g
	}
	hidden := sentGeneration != nil || hasCurrent
	if !store || !sameGen(sentGeneration, currentGeneration) {
		if hidden {
			resp.Header.Del("Set-Cookie")
		}
		return hidden, nil
	}
	next := cloneJars(n.jar)
	total := len(next.Ordinary)
	for _, s := range next.WebLogins {
		total += len(s.Cookies)
	}
	var jar *[]SavedCookie
	if hasCurrent {
		session := next.WebLogins[origin]
		jar = &session.Cookies
	} else {
		jar = &next.Ordinary
	}
	capacity := 3000 - (total - len(*jar))
	for _, raw := range setCookies {
		c, ok := parseSetCookieHeader(u, raw)
		if !ok {
			continue
		}
		upsertCookie(jar, c)
		if len(*jar) > capacity {
			*jar = (*jar)[:len(*jar)-1]
		}
	}
	if hasCurrent {
		session := next.WebLogins[origin]
		session.Cookies = *jar
		next.WebLogins[origin] = session
	} else {
		next.Ordinary = *jar
	}
	if hidden {
		resp.Header.Del("Set-Cookie")
	}
	if err := n.saveJar(next); err != nil {
		return hidden, err
	}
	n.jar = next
	return hidden, nil
}

func sameGen(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func parseSetCookieHeader(u *url.URL, raw string) (SavedCookie, bool) {
	parts := strings.Split(raw, ";")
	if len(parts) == 0 {
		return SavedCookie{}, false
	}
	head := parts[0]
	eq := strings.IndexByte(head, '=')
	if eq <= 0 {
		return SavedCookie{}, false
	}
	name := strings.TrimSpace(head[:eq])
	value := strings.TrimSpace(head[eq+1:])
	if name == "" {
		return SavedCookie{}, false
	}
	path := "/"
	if dir := u.Path; dir != "" {
		if idx := strings.LastIndexByte(dir, '/'); idx >= 0 {
			path = dir[:idx]
			if path == "" {
				path = "/"
			}
		}
	}
	domain := ""
	hasDomain := false
	secure := false
	httpOnly := false
	var expiresAt *uint64
	now := nowMS()
	for _, attr := range parts[1:] {
		attr = strings.TrimSpace(attr)
		lower := strings.ToLower(attr)
		switch {
		case strings.HasPrefix(lower, "domain="):
			domain = strings.TrimSpace(attr[len("domain="):])
			hasDomain = true
		case strings.HasPrefix(lower, "path="):
			path = strings.TrimSpace(attr[len("path="):])
		case lower == "secure":
			secure = true
		case lower == "httponly":
			httpOnly = true
		case strings.HasPrefix(lower, "max-age="):
			age, err := strconv.ParseInt(strings.TrimSpace(attr[len("max-age="):]), 10, 64)
			if err == nil {
				if age <= 0 {
					zero := uint64(0)
					expiresAt = &zero
				} else {
					exp := now + uint64(age)*1000
					expiresAt = &exp
				}
			}
		case strings.HasPrefix(lower, "expires="):
			if expiresAt == nil {
				if t, err := http.ParseTime(strings.TrimSpace(attr[len("expires="):])); err == nil {
					if t.Unix() <= 0 {
						zero := uint64(0)
						expiresAt = &zero
					} else {
						exp := uint64(t.UnixMilli())
						expiresAt = &exp
					}
				}
			}
		}
	}
	c := SavedCookie{
		Name: name, Value: value, Domain: strings.ToLower(u.Hostname()),
		Path: path, HostOnly: !hasDomain, Secure: secure, HTTPOnly: httpOnly, ExpiresAt: expiresAt,
	}
	if hasDomain {
		if parsed, err := parseSavedCookie(u, map[string]any{
			"name": name, "value": value, "domain": domain, "path": path, "hostOnly": false,
			"secure": secure, "httpOnly": httpOnly, "expiresAt": expiresAt,
		}); err == nil {
			c = parsed
		} else {
			return SavedCookie{}, false
		}
	}
	if len(c.Name)+len(c.Value) > 16384 || strings.ContainsAny(c.Name, ";= ") || hasControlChars(c.Name) || hasControlChars(c.Value) || strings.Contains(c.Value, ";") {
		return SavedCookie{}, false
	}
	return c, true
}

func (n *Network) rateLimit(ctx context.Context) error {
	for {
		n.rateMu.Lock()
		elapsed := time.Since(n.rateAt).Seconds()
		n.rateTokens = min(15, n.rateTokens+elapsed*5)
		n.rateAt = time.Now()
		if n.rateTokens >= 1 {
			n.rateTokens -= 1
			n.rateMu.Unlock()
			return nil
		}
		n.rateMu.Unlock()
		select {
		case <-ctx.Done():
			return Cancelled()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (n *Network) acquirePermits(ctx context.Context, host string) (func(), error) {
	n.hostGatesMu.Lock()
	gate, ok := n.hostGates[host]
	if !ok {
		gate = make(chan struct{}, 4)
		n.hostGates[host] = gate
	}
	n.hostGatesMu.Unlock()
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return nil, Cancelled()
	}
	select {
	case n.gate <- struct{}{}:
	case <-ctx.Done():
		<-gate
		return nil, Cancelled()
	}
	return func() {
		<-n.gate
		<-gate
	}, nil
}

func (n *Network) client() *http.Client {
	key := fmt.Sprintf("%d:%t", ProxyGeneration(), n.Strict())
	n.clientMu.Lock()
	defer n.clientMu.Unlock()
	if c, ok := n.clients[key]; ok {
		return c
	}
	c := NewHTTPTransport(n.Strict())
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	n.clients[key] = c
	return c
}

func (n *Network) Request(ctx context.Context, rawURL, method string, headers http.Header, body []byte, cookies, follow bool, queue string) (*http.Response, error) {
	target, err := n.Target(rawURL)
	if err != nil {
		return nil, err
	}
	initialOrigin, _ := originOf(rawURL)
	explicit := cloneHeader(headers)
	for hop := 0; hop <= 5; hop++ {
		if origin, _ := originOf(target.String()); origin != initialOrigin {
			explicit.Del("Authorization")
			explicit.Del("Cookie")
		}
		gen, cookieHeader := n.requestCookies(target, cookies && explicit.Get("Cookie") == "")
		outgoing := cloneHeader(explicit)
		if cookieHeader != "" {
			outgoing.Set("Cookie", cookieHeader)
		}
		if outgoing.Get("User-Agent") == "" {
			outgoing.Set("User-Agent", "HGhub/HPP-dev")
		}
		resp, err := n.send(ctx, target, method, outgoing, body, gen, cookies, queue)
		if err != nil {
			return nil, err
		}
		if follow && isRedirect(resp.StatusCode) {
			if hop == 5 {
				resp.Body.Close()
				return nil, NewError("NETWORK", "重定向次数超过上限")
			}
			location := resp.Header.Get("Location")
			resp.Body.Close()
			if location == "" {
				return nil, NewError("NETWORK", "重定向缺少 Location")
			}
			next, err := RedirectTargetWithMode(target, location, n.Strict())
			if err != nil {
				return nil, NewError("NETWORK", err.Error())
			}
			target = next
			continue
		}
		return resp, nil
	}
	return nil, NewError("NETWORK", "重定向次数超过上限")
}

func cloneHeader(h http.Header) http.Header {
	out := http.Header{}
	for k, vals := range h {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

func isRedirect(status int) bool {
	return status == 301 || status == 302 || status == 303 || status == 307 || status == 308
}

func (n *Network) send(ctx context.Context, target *url.URL, method string, headers http.Header, body []byte, gen *string, cookies bool, queue string) (*http.Response, error) {
	if ctx.Err() != nil {
		return nil, Cancelled()
	}
	host := target.Hostname()
	if err := n.cooldown.check(host); err != nil {
		return nil, err
	}
	var release func()
	var err error
	if queue != "media" {
		release, err = n.acquirePermits(ctx, host)
		if err != nil {
			return nil, err
		}
		if err := n.rateLimit(ctx); err != nil {
			release()
			return nil, err
		}
	}
	if err := n.cooldown.check(host); err != nil {
		if release != nil {
			release()
		}
		return nil, err
	}
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bodyReader)
	if err != nil {
		if release != nil {
			release()
		}
		return nil, NewError("NETWORK", "HTTP 请求失败")
	}
	req.Header = headers
	resp, err := n.client().Do(req)
	if err != nil {
		if release != nil {
			release()
		}
		if ctx.Err() != nil {
			return nil, Cancelled()
		}
		return nil, NewError("NETWORK", connectionError(err))
	}
	if release != nil {
		orig := resp.Body
		resp.Body = &releaseBody{ReadCloser: orig, release: release}
	}
	if _, err := n.receiveCookies(target, resp, gen, cookies); err != nil {
		resp.Body.Close()
		return nil, err
	}
	if resp.StatusCode == 429 || resp.StatusCode == 503 {
		if raw := resp.Header.Get("Retry-After"); raw != "" {
			if secs, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64); err == nil {
				n.cooldown.set(host, secs)
			}
		}
	}
	return resp, nil
}

type releaseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (r *releaseBody) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.release)
	return err
}

func headersFromJSON(v any) (http.Header, error) {
	out := http.Header{}
	if v == nil {
		return out, nil
	}
	if typed, ok := v.(map[string]string); ok {
		converted := make(map[string]any, len(typed))
		for k, val := range typed {
			converted[k] = val
		}
		v = converted
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, Invalid("headers 必须为对象")
	}
	size := 0
	for k, raw := range m {
		name := http.CanonicalHeaderKey(k)
		if name == "" || strings.ContainsAny(k, " \t\r\n:") {
			return nil, Invalid("请求头名称无效")
		}
		lower := strings.ToLower(k)
		if lower == "host" || lower == "content-length" || lower == "connection" || lower == "transfer-encoding" || lower == "accept-encoding" {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			return nil, Invalid("请求头值必须为字符串")
		}
		if hasControlChars(s) && !strings.ContainsAny(s, "\r\n") {
			return nil, Invalid("请求头值无效")
		}
		if strings.ContainsAny(s, "\r\n") {
			return nil, Invalid("请求头值无效")
		}
		size += len(k) + len(s)
		if size > 16384 {
			return nil, Invalid("请求头超过 16 KiB")
		}
		out.Set(name, s)
	}
	return out, nil
}

func headersToMap(h http.Header) map[string]any {
	out := map[string]any{}
	for k, vals := range h {
		lower := strings.ToLower(k)
		if lower == "set-cookie" {
			continue
		}
		cleaned := make([]string, 0, len(vals))
		for _, v := range vals {
			cleaned = append(cleaned, v)
		}
		if len(cleaned) > 0 {
			out[lower] = strings.Join(cleaned, ", ")
		}
	}
	return out
}

func decodeWithCharset(data []byte, label string) (string, error) {
	lower := strings.ToLower(strings.TrimSpace(label))
	if lower == "" || lower == "utf-8" || lower == "utf8" {
		return string(data), nil
	}
	r, err := charset.NewReaderLabel(lower, bytes.NewReader(data))
	if err != nil {
		return "", Invalid("不支持该字符集")
	}
	decoded, err := io.ReadAll(r)
	if err != nil {
		return "", Invalid("不支持该字符集")
	}
	return string(decoded), nil
}

func (n *Network) Fetch(ctx context.Context, p Transfer) (Transfer, error) {
	v := toMap(p.JSON())
	if v == nil {
		return Transfer{}, Invalid("请求参数无效")
	}
	if _, err := headersFromJSON(v["headers"]); err != nil {
		return Transfer{}, err
	}
	method, _ := v["method"].(string)
	if method == "" {
		method = "GET"
	}
	retries := 0
	if raw, ok := v["retry"]; ok {
		r := asFloat(raw)
		if r > 0 {
			retries = min(2, int(r))
		}
	}
	effectiveRaw, _ := headersFromJSON(v["headers"])
	hasAuthHeader := effectiveRaw.Get("Authorization") != ""
	hasCookieHeader := effectiveRaw.Get("Cookie") != ""
	eligible := method == "GET" && stringArg(v, "credentials") == "omit" && !hasAuthHeader && !hasCookieHeader
	if _, ok := v["cache"].(map[string]any); !ok {
		eligible = false
	}
	ttl := 0.0
	stale := 0.0
	if cache, ok := v["cache"].(map[string]any); ok {
		ttl = clampFloat(asFloat(cache["ttlSec"]), 0, 86400)
		stale = clampFloat(asFloat(cache["staleIfErrorSec"]), 0, 604800)
	}
	key := ""
	if eligible {
		keyMap := cloneJSON(v).(map[string]any)
		delete(keyMap, "cache")
		delete(keyMap, "retry")
		delete(keyMap, "timeoutMs")
		hdr := map[string]any{}
		for k, vals := range effectiveRaw {
			hdr[strings.ToLower(k)] = strings.Join(vals, ", ")
		}
		keyMap["headers"] = hdr
		raw, _ := json.Marshal(keyMap)
		key = fmt.Sprintf("%d:%s", ProxyGeneration(), string(raw))
	}
	var staleValue *Transfer
	if eligible {
		n.cacheMu.Lock()
		if entry, ok := n.cache[key]; ok {
			if entry.expires.After(time.Now()) {
				value := entry.value
				n.cacheMu.Unlock()
				return markCached(value), nil
			}
			if time.Since(entry.expires).Seconds() <= stale {
				v := entry.value
				staleValue = &v
			}
		}
		n.cacheMu.Unlock()
	}
	attempt := 0
	for {
		value, err := n.fetchOnce(ctx, p)
		failed := false
		if err != nil {
			pe := AsPluginError(err)
			failed = pe.Code == "NETWORK" || pe.Code == "TIMEOUT"
			if !failed {
				if details := toMap(pe.Details); details != nil {
					if status, ok := details["status"]; ok && asFloat(status) >= 500 {
						failed = true
					}
				}
			}
		} else {
			m := toMap(value.JSON())
			if status, ok := m["status"]; ok && asFloat(status) >= 500 {
				failed = true
			}
		}
		if failed && (method == "GET" || method == "HEAD") && attempt < retries {
			host := ""
			if rawURL, ok := v["url"].(string); ok {
				if u, err := url.Parse(rawURL); err == nil {
					host = u.Hostname()
				}
			}
			if !n.cooldown.cooling(host) {
				delay := 400
				if attempt > 0 {
					delay = 1200
				}
				attempt++
				select {
				case <-ctx.Done():
					return Transfer{}, Cancelled()
				case <-time.After(time.Duration(delay) * time.Millisecond):
				}
				continue
			}
		}
		if failed && staleValue != nil {
			return markCached(*staleValue), nil
		}
		if eligible && err == nil {
			response := toMap(value.JSON())
			if response["ok"] == true {
				headers := toMap(response["headers"])
				control, _ := headers["cache-control"].(string)
				controlLower := strings.ToLower(control)
				vary, _ := headers["vary"].(string)
				varyStar := false
				for _, part := range strings.Split(vary, ",") {
					if strings.TrimSpace(part) == "*" {
						varyStar = true
					}
				}
				noStore := false
				for _, part := range strings.Split(controlLower, ",") {
					if strings.TrimSpace(part) == "no-store" {
						noStore = true
					}
				}
				setCookies, _ := toSlice(response["setCookies"])
				if len(setCookies) == 0 && !varyStar && !noStore && ttl > 0 {
					raw, _ := json.Marshal(value.JSON())
					size := len(raw)
					if size <= 8*1024*1024 {
						n.cacheMu.Lock()
						delete(n.cache, key)
						total := size
						for _, e := range n.cache {
							total += e.bytes
						}
						for len(n.cache) > 0 && total > 8*1024*1024 {
							var oldestKey string
							var oldest time.Time
							for k, e := range n.cache {
								if oldestKey == "" || e.expires.Before(oldest) {
									oldestKey = k
									oldest = e.expires
								}
							}
							total -= n.cache[oldestKey].bytes
							delete(n.cache, oldestKey)
						}
						n.cache[key] = cachedResponse{
							value:   value,
							expires: time.Now().Add(time.Duration(ttl * float64(time.Second))),
							bytes:   size,
						}
						n.cacheMu.Unlock()
					}
				}
			}
		}
		if err != nil {
			return Transfer{}, err
		}
		return value, nil
	}
}

func clampFloat(v, lo, hi float64) float64 {
	if v != v {
		return 0
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func markCached(t Transfer) Transfer {
	if t.T == "object" {
		if obj, ok := t.V.(map[string]Transfer); ok {
			obj["fromCache"] = Transfer{T: "bool", V: true}
		}
	}
	return t
}

func (n *Network) fetchOnce(ctx context.Context, p Transfer) (Transfer, error) {
	v := toMap(p.JSON())
	timeoutMS := int(asFloat(v["timeoutMs"]))
	if timeoutMS <= 0 {
		timeoutMS = 15000
	}
	timeoutMS = max(1, min(30000, timeoutMS))
	workCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	rawURL, _ := v["url"].(string)
	if rawURL == "" {
		return Transfer{}, Invalid("缺少请求 URL")
	}
	u, err := n.Target(rawURL)
	if err != nil {
		return Transfer{}, err
	}
	if query, ok := v["query"].(map[string]any); ok {
		q := u.Query()
		keys := make([]string, 0, len(query))
		for k := range query {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			val := query[k]
			if s, ok := val.(string); ok {
				q.Add(k, s)
			} else if val != nil {
				q.Add(k, jsonScalarString(val))
			}
		}
		u.RawQuery = q.Encode()
	}
	method, _ := v["method"].(string)
	if method == "" {
		method = "GET"
	}
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE":
	default:
		return Transfer{}, Invalid("不支持该请求 method")
	}
	headers, err := headersFromJSON(v["headers"])
	if err != nil {
		return Transfer{}, err
	}
	var body []byte
	if b, ok := p.Field("body"); ok {
		if method == "GET" || method == "HEAD" {
			return Transfer{}, Invalid("GET/HEAD 不允许 body")
		}
		jsonBody := b.JSON()
		bm := toMap(jsonBody)
		if bm != nil {
			if j, has := bm["json"]; has {
				if headers.Get("Content-Type") == "" {
					headers.Set("Content-Type", "application/json")
				}
				encoded, err := json.Marshal(j)
				if err != nil {
					return Transfer{}, Invalid("无法传递数据")
				}
				body = encoded
			} else if formRaw, has := bm["form"]; has {
				form, ok := formRaw.(map[string]any)
				if !ok {
					return Transfer{}, Invalid("form 值必须为字符串")
				}
				if headers.Get("Content-Type") == "" {
					headers.Set("Content-Type", "application/x-www-form-urlencoded")
				}
				values := url.Values{}
				keys := make([]string, 0, len(form))
				for k := range form {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					s, ok := form[k].(string)
					if !ok {
						return Transfer{}, Invalid("form 值必须为字符串")
					}
					values.Add(k, s)
				}
				body = []byte(values.Encode())
			} else {
				body, err = b.Bytes()
				if err != nil {
					return Transfer{}, err
				}
			}
		} else {
			body, err = b.Bytes()
			if err != nil {
				return Transfer{}, err
			}
		}
		if len(body) > 1024*1024 {
			return Transfer{}, Invalid("请求 body 超过 1 MiB")
		}
	}
	follow := body == nil && stringArg(v, "redirect") != "manual"
	maxBytes := 2 * 1024 * 1024
	if raw, ok := v["maxBytes"]; ok {
		maxBytes = max(1, min(8*1024*1024, int(asFloat(raw))))
	}
	cookies := stringArg(v, "credentials") != "omit"
	resp, err := n.Request(workCtx, u.String(), method, headers, body, cookies, follow, "api")
	if err != nil {
		if workCtx.Err() == context.DeadlineExceeded {
			return Transfer{}, Timeout()
		}
		return Transfer{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		if workCtx.Err() == context.DeadlineExceeded {
			return Transfer{}, Timeout()
		}
		return Transfer{}, NewError("NETWORK", "服务器响应读取失败")
	}
	if len(data) > maxBytes {
		return Transfer{}, Invalid("响应超过大小上限")
	}
	meta := map[string]any{
		"status":     resp.StatusCode,
		"ok":         resp.StatusCode >= 200 && resp.StatusCode < 300,
		"url":        resp.Request.URL.String(),
		"headers":    headersToMap(resp.Header),
		"setCookies": nonNilStrings(resp.Header.Values("Set-Cookie")),
		"fromCache":  false,
	}
	charsetLabel := stringArg(v, "charset")
	if charsetLabel == "" {
		contentType := resp.Header.Get("Content-Type")
		if contentType != "" {
			if _, params, err := mime.ParseMediaType(contentType); err == nil {
				charsetLabel = params["charset"]
			}
		}
	}
	if charsetLabel == "" {
		charsetLabel = "utf-8"
	}
	var dataValue any
	switch stringArg(v, "responseType") {
	case "bytes":
		dataValue = []byte(data)
	default:
		text, err := decodeWithCharset(data, charsetLabel)
		if err != nil {
			return Transfer{}, err
		}
		if stringArg(v, "responseType") == "json" {
			var parsed any
			if err := json.Unmarshal([]byte(text), &parsed); err != nil {
				e := NewError("UPSTREAM_CHANGED", "响应不是合法 JSON")
				e.Details = map[string]any{"status": resp.StatusCode}
				return Transfer{}, e
			}
			dataValue = parsed
		} else {
			dataValue = text
		}
	}
	meta["data"] = dataValue
	result := FromJSON(meta)
	if err := result.Validate(8 * 1024 * 1024); err != nil {
		return Transfer{}, err
	}
	return result, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func jsonScalarString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

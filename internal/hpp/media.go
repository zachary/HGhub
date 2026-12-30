package hpp

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type PlaybackSelection struct {
	StreamIndex         int
	ResolverID          *string
	ResolverHost        *string
	ResolverServers     map[string]string
	ResolverStreamIndex int
}

type PreparedMedia struct {
	Version    uint64 `json:"version"`
	SessionID  string `json:"sessionId"`
	URL        string `json:"url"`
	Format     string `json:"format"`
	ProviderID string `json:"providerId"`
	Playback   any    `json:"playback"`
	Choices    any    `json:"choices"`
}

type mediaResource struct {
	provider         string
	url              string
	headers          any
	kind             string
	subtitleFormat   *string
	transforms       any
	credentialOrigin string
}

type providerRef struct {
	network  *Network
	revision string
}

type refreshInput struct {
	pluginID  string
	method    string
	params    map[string]any
	selection PlaybackSelection
}

type mediaSession struct {
	version      uint64
	refreshInput *refreshInput
	mu           sync.Mutex
	prepared     *PreparedMedia
	playback     atomic.Bool
	providers    map[string]providerRef
	ctx          context.Context
	cancel       context.CancelFunc
	cancelled    atomic.Bool
	resourcesMu  sync.Mutex
	resources    []mediaResource
	expiresAt    *uint64
}

func (s *mediaSession) registerResource(r mediaResource) (int, error) {
	s.resourcesMu.Lock()
	defer s.resourcesMu.Unlock()
	for i, existing := range s.resources {
		if existing.provider == r.provider && existing.url == r.url && existing.kind == r.kind &&
			existing.credentialOrigin == r.credentialOrigin && fmt.Sprintf("%v", existing.headers) == fmt.Sprintf("%v", r.headers) &&
			fmt.Sprintf("%v", existing.transforms) == fmt.Sprintf("%v", r.transforms) {
			return i, nil
		}
	}
	if len(s.resources) >= 50000 {
		return 0, Invalid("媒体会话资源数量超限")
	}
	s.resources = append(s.resources, r)
	return len(s.resources) - 1, nil
}

type mediaServer struct {
	once sync.Once
	base string
	err  error
}

func (m *PluginManager) startMediaServer() (string, error) {
	m.mediaServer.once.Do(func() {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			m.mediaServer.err = err
			return
		}
		m.mediaServer.base = fmt.Sprintf("http://127.0.0.1:%d", listener.Addr().(*net.TCPAddr).Port)
		server := &http.Server{Handler: http.HandlerFunc(m.serveMediaHTTP)}
		go func() {
			_ = server.Serve(listener)
		}()
	})
	return m.mediaServer.base, m.mediaServer.err
}

func streamChoices(playback map[string]any) []any {
	streams, _ := toSlice(playback["streams"])
	out := make([]any, 0, len(streams))
	for i, item := range streams {
		s := toMap(item)
		if s == nil {
			continue
		}
		entry := map[string]any{"index": i}
		for _, key := range []string{"label", "height", "bitrate", "codec", "kind", "format", "serverId"} {
			if v, ok := s[key]; ok {
				entry[key] = v
			}
		}
		out = append(out, entry)
	}
	return out
}

func effectiveHeaders(meta Meta, extra any) (map[string]any, error) {
	merged := http.Header{}
	base, err := headersFromJSON(meta.DefaultHeaders)
	if err != nil {
		return nil, err
	}
	for k, vals := range base {
		for _, v := range vals {
			merged.Add(k, v)
		}
	}
	if extra != nil {
		ext, err := headersFromJSON(extra)
		if err != nil {
			return nil, err
		}
		for k, vals := range ext {
			merged.Del(k)
			for _, v := range vals {
				merged.Add(k, v)
			}
		}
	}
	out := map[string]any{}
	for k, vals := range merged {
		out[strings.ToLower(k)] = strings.Join(vals, ", ")
	}
	return out, nil
}

func nonCredentialHeaders(headers any) map[string]any {
	out := map[string]any{}
	if m := toMap(headers); m != nil {
		for k, v := range m {
			lower := strings.ToLower(k)
			if lower == "cookie" || lower == "authorization" {
				continue
			}
			out[k] = v
		}
	}
	return out
}

func originForURL(raw string) (string, error) {
	origin, err := originOf(raw)
	if err != nil {
		return "", Invalid("媒体 URL 无效")
	}
	return origin, nil
}

func newMediaResource(provider string, stream map[string]any, headers any, kind string) (mediaResource, error) {
	raw, ok := stream["url"].(string)
	if !ok || raw == "" {
		return mediaResource{}, Invalid("资源缺少 URL")
	}
	credentialOrigin, err := originForURL(raw)
	if err != nil {
		return mediaResource{}, err
	}
	var subtitleFormat *string
	if kind == "subtitle" {
		if f, ok := stream["format"].(string); ok {
			subtitleFormat = &f
		}
	}
	return mediaResource{
		provider: provider, url: raw, headers: headers, kind: kind,
		subtitleFormat: subtitleFormat, transforms: stream["transforms"], credentialOrigin: credentialOrigin,
	}, nil
}

func hostMatchesPattern(pattern, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host, err := resolverHostname(u.Hostname())
	if err != nil {
		return false
	}
	if pattern == "*" {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		domain, err := resolverHostname(strings.TrimPrefix(pattern, "*."))
		if err != nil {
			return false
		}
		return len(host) > len(domain)+1 && strings.HasSuffix(host, "."+domain)
	}
	p, err := resolverHostname(pattern)
	return err == nil && host == p
}

func (m *PluginManager) PrepareAssets(pluginID string, assets []any) (any, error) {
	if len(assets) > 200 {
		return nil, Invalid("图片批次过大")
	}
	base, err := m.startMediaServer()
	if err != nil {
		return nil, err
	}
	meta, err := m.Meta(pluginID)
	if err != nil {
		return nil, err
	}
	network, err := m.network(pluginID)
	if err != nil {
		return nil, err
	}
	revision, err := m.revision(pluginID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	session := &mediaSession{
		version:   0,
		providers: map[string]providerRef{pluginID: {network: network, revision: revision}},
		ctx:       ctx,
		cancel:    cancel,
		resources: []mediaResource{},
	}
	id := newUUID()
	urls := make([]string, 0, len(assets))
	for _, asset := range assets {
		valid, err := validateResource(asset, meta.AllowInsecureHTTP)
		if err != nil {
			cancel()
			return nil, err
		}
		var assetMap map[string]any
		if s, ok := valid.(string); ok {
			assetMap = map[string]any{"url": s}
		} else {
			assetMap = valid.(map[string]any)
		}
		assetMap["transforms"] = map[string]any{"image": assetMap["transform"]}
		headers, err := effectiveHeaders(meta, assetMap["headers"])
		if err != nil {
			cancel()
			return nil, err
		}
		index, err := session.registerResource(mediaResource{
			provider: pluginID, url: assetMap["url"].(string), headers: headers, kind: "image",
			transforms: assetMap["transforms"], credentialOrigin: mustOrigin(assetMap["url"].(string)),
		})
		if err != nil {
			cancel()
			return nil, err
		}
		urls = append(urls, fmt.Sprintf("%s/hpp/%s/%d", base, id, index))
	}
	m.sessionsMu.Lock()
	if len(m.sessions) >= 64 {
		m.sessionsMu.Unlock()
		cancel()
		return nil, NewError("RATE_LIMITED", "媒体会话数量超限")
	}
	m.sessions[id] = session
	m.sessionsMu.Unlock()
	return map[string]any{"sessionId": id, "urls": urls}, nil
}

func mustOrigin(raw string) string {
	origin, _ := originOf(raw)
	return origin
}

func (m *PluginManager) PrepareMedia(pluginID string, params map[string]any, selection PlaybackSelection, requestID string) (*PreparedMedia, error) {
	return m.PrepareContentSelected(pluginID, "media.resolvePlayback", params, selection, requestID)
}

func (m *PluginManager) PrepareContentSelected(pluginID, method string, params map[string]any, selection PlaybackSelection, requestID string) (*PreparedMedia, error) {
	prepared, err := m.prepareContent(pluginID, method, params, selection, requestID, nil, "")
	return prepared, err
}

func (m *PluginManager) prepareContent(pluginID, method string, params map[string]any, selection PlaybackSelection, requestID string, replacement *mediaSession, replacementID string) (*PreparedMedia, error) {
	if method != "media.resolvePlayback" && method != "live.resolve" && method != "articles.getDetail" {
		return nil, Invalid("未知播放能力")
	}
	meta, err := m.Meta(pluginID)
	if err != nil {
		return nil, err
	}
	budgetMethod := method
	if method == "articles.getDetail" {
		budgetMethod = "media.resolvePlayback"
	}
	budget := meta.Budget(budgetMethod)
	resultCh := make(chan struct {
		value any
		err   error
	}, 1)
	go func() {
		callParams := params
		if method == "articles.getDetail" {
			callParams = map[string]any{"id": params["articleId"]}
		}
		value, err := m.Call(pluginID, method, callParams, requestID)
		resultCh <- struct {
			value any
			err   error
		}{value, err}
	}()
	var playbackRaw any
	select {
	case res := <-resultCh:
		if res.err != nil {
			return nil, res.err
		}
		playbackRaw = res.value
	case <-time.After(budget):
		m.Cancel(requestID)
		return nil, Timeout()
	}
	playback := toMap(playbackRaw)
	if playback == nil {
		return nil, Internal("插件返回值必须为对象")
	}
	if method == "articles.getDetail" {
		valid, err := validatePlayback(map[string]any{"streams": playback["streams"]}, meta.AllowInsecureHTTP, false)
		if err != nil {
			return nil, err
		}
		playback = valid.(map[string]any)
	}
	streams, _ := toSlice(playback["streams"])
	if selection.StreamIndex < 0 || selection.StreamIndex >= len(streams) {
		return nil, Invalid("播放流序号不存在")
	}
	selected := toMap(streams[selection.StreamIndex])
	provider := pluginID
	servers := playback["servers"]
	if servers == nil {
		servers = []any{}
	}
	streamsChoices := streamChoices(playback)
	sourceChoices := map[string]any{
		"pluginId": pluginID, "servers": servers, "streams": streamsChoices, "streamIndex": selection.StreamIndex,
	}
	if raw, ok := selected["serverId"]; ok {
		sourceChoices["serverId"] = raw
	} else if raw, ok := params["serverId"]; ok {
		sourceChoices["serverId"] = raw
	}
	choices := map[string]any{"source": sourceChoices}
	type subtitleSource struct {
		owner string
		track map[string]any
	}
	var subtitleProviders []subtitleSource
	if subs, ok := toSlice(playback["subtitles"]); ok {
		for _, item := range subs {
			if tm := toMap(item); tm != nil {
				subtitleProviders = append(subtitleProviders, subtitleSource{owner: provider, track: tm})
			}
		}
	}
	base, err := m.startMediaServer()
	if err != nil {
		return nil, err
	}
	providers := map[string]providerRef{}
	network, err := m.network(pluginID)
	if err != nil {
		return nil, err
	}
	revision, err := m.revision(pluginID)
	if err != nil {
		return nil, err
	}
	providers[pluginID] = providerRef{network: network, revision: revision}
	if selected["kind"] == "page" {
		pageURL, _ := selected["url"].(string)
		parsed, err := url.Parse(pageURL)
		if err != nil || parsed.Hostname() == "" {
			return nil, Invalid("媒体 URL 无效")
		}
		host, err := resolverHostname(parsed.Hostname())
		if err != nil {
			return nil, err
		}
		_, hasResolverID := selected["resolverId"].(string)
		var wanted *string
		if rid, ok := selected["resolverId"].(string); ok && rid != "" {
			wanted = &rid
		} else if selection.ResolverID != nil && (selection.ResolverHost == nil || *selection.ResolverHost == host) {
			wanted = selection.ResolverID
		}
		type resolverInfo struct {
			id     string
			name   string
			meta   Meta
			status string
		}
		installed := []resolverInfo{}
		m.pluginsMu.RLock()
		for _, p := range m.plugins {
			p.mu.Lock()
			info := infoLocked(p)
			metaSnap := p.entry.Meta
			p.mu.Unlock()
			if info.Enabled && metaSnap.Kind == "resolver" && (info.Status == "ready" || info.Status == "unloaded") {
				installed = append(installed, resolverInfo{id: metaSnap.ID, name: metaSnap.Name, meta: metaSnap, status: info.Status})
			}
		}
		m.pluginsMu.RUnlock()
		sort.Slice(installed, func(i, j int) bool { return installed[i].id < installed[j].id })
		var matching []resolverInfo
		for _, r := range installed {
			for _, pat := range r.meta.Matches {
				if hostMatchesPattern(pat, pageURL) {
					matching = append(matching, r)
					break
				}
			}
		}
		offered := matching
		if len(offered) == 0 {
			offered = installed
		}
		routeResolvers := make([]any, 0, len(offered))
		for _, r := range offered {
			routeResolvers = append(routeResolvers, map[string]any{"id": r.id, "name": r.name})
		}
		route := map[string]any{"host": host, "forced": hasResolverID, "resolvers": routeResolvers}
		choices["resolverRoute"] = route
		saved, hasSaved := m.resolverPreferences.Get()[host]
		var chosen *resolverInfo
		if wanted != nil {
			for i := range installed {
				if installed[i].id == *wanted {
					chosen = &installed[i]
					break
				}
			}
			if chosen == nil {
				e := NewError("UNSUPPORTED", "指定解析器不可用")
				e.PlaybackChoices = choices
				return nil, e
			}
		} else {
			if hasSaved {
				for i := range matching {
					if matching[i].id == saved {
						chosen = &matching[i]
						break
					}
				}
			}
			if chosen == nil {
				if len(matching) == 1 {
					chosen = &matching[0]
				} else {
					msg := "请选择匹配的解析器"
					if len(matching) == 0 {
						msg = "该来源需要安装或手动选择解析器"
					}
					e := NewError("INTERACTION_REQUIRED", msg)
					e.Details = map[string]any{"resolverHost": host, "resolvers": routeResolvers}
					e.PlaybackChoices = choices
					return nil, e
				}
			}
		}
		provider = chosen.id
		route["selectedId"] = provider
		resolverNet, err := m.network(provider)
		if err != nil {
			return nil, err
		}
		resolverRev, err := m.revision(provider)
		if err != nil {
			return nil, err
		}
		providers[provider] = providerRef{network: resolverNet, revision: resolverRev}
		sourceMeta, err := m.Meta(pluginID)
		if err != nil {
			return nil, err
		}
		sourceHeaders, err := effectiveHeaders(sourceMeta, selected["headers"])
		if err != nil {
			return nil, err
		}
		resolverParams := map[string]any{
			"url": pageURL, "headers": nonCredentialHeaders(sourceHeaders),
			"reason": params["reason"], "codecs": params["codecs"],
		}
		if h, ok := params["maxHeight"]; ok {
			resolverParams["maxHeight"] = h
		}
		resolverServerID := selection.ResolverServers[provider]
		if resolverServerID != "" {
			resolverParams["serverId"] = resolverServerID
		}
		resolvedRaw, err := m.Call(provider, "resolver.resolve", resolverParams, requestID)
		if err != nil {
			pe := AsPluginError(err)
			pe.PlaybackChoices = choices
			return nil, pe
		}
		resolved := toMap(resolvedRaw)
		resolvedStreams, _ := toSlice(resolved["streams"])
		if selection.ResolverStreamIndex < 0 || selection.ResolverStreamIndex >= len(resolvedStreams) {
			return nil, Internal("解析器没有可播放流")
		}
		selected = toMap(resolvedStreams[selection.ResolverStreamIndex])
		resolvedServers := resolved["servers"]
		if resolvedServers == nil {
			resolvedServers = []any{}
		}
		resolverChoices := map[string]any{
			"pluginId": provider, "name": chosen.name, "servers": resolvedServers,
			"streams": streamChoices(resolved), "streamIndex": selection.ResolverStreamIndex,
		}
		if raw, ok := selected["serverId"]; ok {
			resolverChoices["serverId"] = raw
		} else if resolverServerID != "" {
			resolverChoices["serverId"] = resolverServerID
		}
		choices["resolver"] = resolverChoices
		if rsubs, ok := toSlice(resolved["subtitles"]); ok {
			for _, item := range rsubs {
				if tm := toMap(item); tm != nil {
					subtitleProviders = append(subtitleProviders, subtitleSource{owner: provider, track: tm})
				}
			}
		}
		for _, key := range []string{"durationSec", "resumeSec", "skip"} {
			if v, ok := resolved[key]; ok {
				playback[key] = v
			}
		}
		if raw, ok := playback["expiresAt"]; ok && raw != nil {
			if raw2, ok := resolved["expiresAt"]; ok && raw2 != nil {
				a, b := asFloat(raw), asFloat(raw2)
				if b < a {
					playback["expiresAt"] = raw2
				}
			}
		} else if raw2, ok := resolved["expiresAt"]; ok {
			playback["expiresAt"] = raw2
		} else {
			playback["expiresAt"] = nil
		}
		playback["streams"] = resolved["streams"]
	}
	if selected["kind"] == "external" {
		ext := toMap(selected["external"])
		external := map[string]any{"url": selected["url"], "expiresAt": playback["expiresAt"]}
		if ext != nil {
			external["app"] = ext["app"]
			external["mime"] = ext["mime"]
		} else {
			external["app"] = nil
			external["mime"] = nil
		}
		choices["external"] = external
		e := NewError("INTERACTION_REQUIRED", "该流需要在外部应用中打开")
		e.PlaybackChoices = choices
		return nil, e
	}
	format, _ := selected["format"].(string)
	if format != "hls" && format != "progressive" {
		e := NewError("UNSUPPORTED", "当前播放器尚不支持该媒体格式")
		e.PlaybackChoices = choices
		return nil, e
	}
	if format == "progressive" {
		if transforms := toMap(selected["transforms"]); len(transforms) > 0 {
			return nil, NewError("UNSUPPORTED", "不支持对完整普通视频执行字节变换")
		}
	}
	refresh := &refreshInput{
		pluginID: pluginID, method: method, params: cloneJSON(params).(map[string]any), selection: selection,
	}
	if serverID, ok := sourceChoices["serverId"].(string); ok && serverID != "" {
		refresh.params["serverId"] = serverID
	}
	if resolverChoices, ok := choices["resolver"].(map[string]any); ok {
		if rid, ok := resolverChoices["pluginId"].(string); ok && rid != "" {
			refresh.selection.ResolverID = &rid
			if host, ok := choices["resolverRoute"].(map[string]any)["host"].(string); ok {
				refresh.selection.ResolverHost = &host
			}
			if sid, ok := resolverChoices["serverId"].(string); ok && sid != "" {
				if refresh.selection.ResolverServers == nil {
					refresh.selection.ResolverServers = map[string]string{}
				}
				refresh.selection.ResolverServers[rid] = sid
			}
		}
	}
	version := uint64(0)
	if replacement != nil {
		version = replacement.version + 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	expiresAt := uint64PtrFromAny(playback["expiresAt"])
	session := &mediaSession{
		version: version, refreshInput: refresh, providers: providers,
		ctx: ctx, cancel: cancel, expiresAt: expiresAt, resources: []mediaResource{},
	}
	session.playback.Store(stringArg(params, "reason") != "preload")
	providerMeta, err := m.Meta(provider)
	if err != nil {
		cancel()
		return nil, err
	}
	rootHeaders, err := effectiveHeaders(providerMeta, selected["headers"])
	if err != nil {
		cancel()
		return nil, err
	}
	rootKind := "media"
	if format == "hls" {
		rootKind = "playlist"
	}
	rootIndex, err := session.registerResource(mediaResource{
		provider: provider, url: selected["url"].(string), headers: rootHeaders, kind: rootKind,
		transforms: selected["transforms"], credentialOrigin: mustOrigin(selected["url"].(string)),
	})
	if err != nil {
		cancel()
		return nil, err
	}
	id := newUUID()
	if replacement != nil && replacementID != "" {
		id = replacementID
	}
	defaultTrack := -1
	for i, src := range subtitleProviders {
		format, _ := src.track["format"].(string)
		if src.owner == provider && format != "ass" && src.track["default"] == true {
			defaultTrack = i
			break
		}
	}
	if defaultTrack < 0 {
		for i, src := range subtitleProviders {
			format, _ := src.track["format"].(string)
			if format != "ass" && src.track["default"] == true {
				defaultTrack = i
				break
			}
		}
	}
	subtitles := make([]any, 0, len(subtitleProviders))
	for trackIndex, src := range subtitleProviders {
		trackFormat, _ := src.track["format"].(string)
		if trackFormat == "ass" {
			continue
		}
		ownerMeta, err := m.Meta(src.owner)
		if err != nil {
			cancel()
			return nil, err
		}
		headers, err := effectiveHeaders(ownerMeta, src.track["headers"])
		if err != nil {
			cancel()
			return nil, err
		}
		track := cloneJSON(src.track).(map[string]any)
		index, err := session.registerResource(mediaResource{
			provider: src.owner, url: track["url"].(string), headers: headers, kind: "subtitle",
			subtitleFormat: &trackFormat, credentialOrigin: mustOrigin(track["url"].(string)),
		})
		if err != nil {
			cancel()
			return nil, err
		}
		track["url"] = fmt.Sprintf("%s/hpp/%s/%d?v=%d", base, id, index, session.version)
		if trackFormat == "srt" {
			track["format"] = "vtt"
		}
		if _, ok := track["default"]; ok {
			track["default"] = defaultTrack == trackIndex
		}
		delete(track, "headers")
		subtitles = append(subtitles, track)
	}
	playback["subtitles"] = subtitles
	delete(playback, "streams")
	prepared := &PreparedMedia{
		Version: session.version, SessionID: id,
		URL:        fmt.Sprintf("%s/hpp/%s/%d?v=%d", base, id, rootIndex, session.version),
		Format:     format,
		ProviderID: provider,
		Playback:   playback,
		Choices:    choices,
	}
	session.mu.Lock()
	session.prepared = prepared
	session.mu.Unlock()
	m.sessionsMu.Lock()
	if replacement != nil {
		if !replacement.cancelled.Load() && (replacementID == "" || m.sessions[replacementID] == replacement) {
			if oldPlayback := replacement.playback.Load(); oldPlayback {
				session.playback.Store(true)
			}
		} else {
			m.sessionsMu.Unlock()
			cancel()
			return nil, Cancelled()
		}
	} else if len(m.sessions) >= 64 {
		m.sessionsMu.Unlock()
		cancel()
		return nil, NewError("RATE_LIMITED", "媒体会话数量超限，请关闭闲置播放")
	}
	m.sessions[id] = session
	m.sessionsMu.Unlock()
	if replacement != nil {
		replacement.cancel()
		replacement.cancelled.Store(true)
	}
	return prepared, nil
}

func uint64PtrFromAny(v any) *uint64 {
	if v == nil {
		return nil
	}
	f := asFloat(v)
	if f <= 0 || f != f {
		return nil
	}
	n := uint64(f)
	return &n
}

func (m *PluginManager) PreloadMedia(sessionID string, positionSec float64) (any, error) {
	m.sessionsMu.Lock()
	_, ok := m.sessions[sessionID]
	m.sessionsMu.Unlock()
	if !ok {
		return nil, NewError("NOT_FOUND", "媒体会话已释放")
	}
	return map[string]any{"bytes": 0}, nil
}

func (m *PluginManager) CancelPreload(sessionID string) {}

func (m *PluginManager) MediaActivity(sessionID string, playing bool, version *uint64) error {
	m.sessionsMu.Lock()
	session, ok := m.sessions[sessionID]
	m.sessionsMu.Unlock()
	if !ok {
		return NewError("NOT_FOUND", "媒体会话已释放")
	}
	if version == nil || *version == session.version {
		session.playback.Store(playing)
	}
	return nil
}

func (m *PluginManager) ReleaseMedia(sessionID string) {
	m.sessionsMu.Lock()
	session, ok := m.sessions[sessionID]
	if ok {
		delete(m.sessions, sessionID)
	}
	m.sessionsMu.Unlock()
	if ok {
		session.cancel()
		session.cancelled.Store(true)
	}
}

func (m *PluginManager) releasePluginSessions(pluginID string) {
	m.sessionsMu.Lock()
	var removed []*mediaSession
	for id, session := range m.sessions {
		if _, ok := session.providers[pluginID]; ok {
			removed = append(removed, session)
			delete(m.sessions, id)
		}
	}
	m.sessionsMu.Unlock()
	for _, session := range removed {
		session.cancel()
		session.cancelled.Store(true)
	}
}

func (m *PluginManager) hasPlayback() bool {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, session := range m.sessions {
		if !session.cancelled.Load() && session.playback.Load() {
			return true
		}
	}
	return false
}

func (m *PluginManager) hasActivePluginSession(id string) bool {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, session := range m.sessions {
		if !session.cancelled.Load() {
			if _, ok := session.providers[id]; ok {
				return true
			}
		}
	}
	return false
}

func (m *PluginManager) RefreshMedia(sessionID string, version uint64, requestID string) (*PreparedMedia, error) {
	if requestID == "" || len(requestID) > 128 {
		return nil, Invalid("requestId 无效")
	}
	m.sessionsMu.Lock()
	session, ok := m.sessions[sessionID]
	m.sessionsMu.Unlock()
	if !ok {
		return nil, NewError("NOT_FOUND", "媒体会话已释放")
	}
	if session.cancelled.Load() {
		return nil, Cancelled()
	}
	if version < session.version {
		session.mu.Lock()
		prepared := session.prepared
		session.mu.Unlock()
		if prepared == nil {
			return nil, Invalid("图片会话不能刷新")
		}
		return prepared, nil
	}
	if version != session.version {
		return nil, Invalid("媒体版本无效")
	}
	if session.refreshInput == nil {
		return nil, Invalid("图片会话不能刷新")
	}
	input := *session.refreshInput
	for owner, ref := range session.providers {
		currentRevis, err := m.revision(owner)
		if err != nil || currentRevis != ref.revision {
			return nil, Cancelled()
		}
	}
	params := cloneJSON(input.params).(map[string]any)
	params["reason"] = "refresh"
	internalID := newUUID()
	return m.prepareContent(input.pluginID, input.method, params, input.selection, internalID, session, sessionID)
}

func (m *PluginManager) serveMediaHTTP(w http.ResponseWriter, r *http.Request) {
	addCors := func() {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Range, If-Range")
		h.Set("Access-Control-Expose-Headers", "Content-Range, Accept-Ranges, Content-Length")
	}
	addCors()
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	statusFor := func(err error) int {
		switch AsPluginError(err).Code {
		case "NOT_FOUND":
			return http.StatusNotFound
		case "CANCELLED":
			return http.StatusGone
		case "AUTH_EXPIRED":
			return http.StatusUnauthorized
		case "UNSUPPORTED":
			return http.StatusUnprocessableEntity
		default:
			return http.StatusBadGateway
		}
	}
	fail := func(err error) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(statusFor(err))
		_, _ = io.WriteString(w, AsPluginError(err).Message)
	}
	path := strings.TrimPrefix(r.URL.Path, "/hpp/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) != 2 {
		fail(NewError("NOT_FOUND", "媒体资源不存在"))
		return
	}
	sessionID := parts[0]
	index, err := strconv.Atoi(parts[1])
	if err != nil || index < 0 {
		fail(NewError("NOT_FOUND", "媒体资源不存在"))
		return
	}
	m.sessionsMu.Lock()
	session, ok := m.sessions[sessionID]
	m.sessionsMu.Unlock()
	if !ok {
		fail(NewError("NOT_FOUND", "媒体会话已释放"))
		return
	}
	if session.cancelled.Load() {
		fail(Cancelled())
		return
	}
	version := uint64(0)
	if v := r.URL.Query().Get("v"); v != "" {
		parsed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			fail(Invalid("媒体版本无效"))
			return
		}
		version = parsed
	}
	if version != session.version {
		fail(Cancelled())
		return
	}
	for owner, ref := range session.providers {
		current, err := m.revision(owner)
		if err != nil || current != ref.revision {
			fail(Cancelled())
			return
		}
	}
	if session.expiresAt != nil && *session.expiresAt <= nowMS() {
		fail(NewError("AUTH_EXPIRED", "播放地址已过期，请刷新播放"))
		return
	}
	session.resourcesMu.Lock()
	if index >= len(session.resources) {
		session.resourcesMu.Unlock()
		fail(NewError("NOT_FOUND", "媒体资源不存在"))
		return
	}
	resource := session.resources[index]
	session.resourcesMu.Unlock()
	if err := m.proxyMediaResource(w, r, session, sessionID, index, resource); err != nil {
		fail(err)
	}
}

func (m *PluginManager) proxyMediaResource(w http.ResponseWriter, r *http.Request, session *mediaSession, sessionID string, index int, resource mediaResource) error {
	provider, ok := session.providers[resource.provider]
	if !ok {
		return Internal("媒体提供者不可用")
	}
	network := provider.network
	transform := any(nil)
	if transforms := toMap(resource.transforms); transforms != nil {
		transform = transforms[resource.kind]
		if transform == nil {
			transform = nil
		}
	}
	buffered := resource.kind == "playlist" || (resource.subtitleFormat != nil && *resource.subtitleFormat == "srt") || transform != nil
	headers, err := headersFromJSON(resource.headers)
	if err != nil {
		return err
	}
	if origin, _ := originOf(resource.url); origin != resource.credentialOrigin {
		headers.Del("Authorization")
		headers.Del("Cookie")
	}
	if !buffered {
		for _, k := range []string{"Range", "If-Range"} {
			if v := r.Header.Get(k); v != "" {
				headers.Set(k, v)
			}
		}
	}
	ctx, cancel := context.WithTimeout(session.ctx, 20*time.Second)
	defer cancel()
	method := r.Method
	if buffered {
		method = http.MethodGet
	}
	upstream, err := network.Request(ctx, resource.url, method, headers, nil, true, true, "media")
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return Timeout()
		}
		return err
	}
	defer upstream.Body.Close()
	status := upstream.StatusCode
	finalURL := upstream.Request.URL
	if buffered && (status < 200 || status >= 300) {
		if retryAfter := upstream.Header.Get("Retry-After"); retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		return nil
	}
	if !buffered {
		if retryAfter := upstream.Header.Get("Retry-After"); retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
			if v := upstream.Header.Get(k); v != "" {
				w.Header().Set(k, v)
			}
		}
		w.WriteHeader(status)
		if method == http.MethodHead {
			return nil
		}
		_, err := io.Copy(w, &idleTimeoutReader{reader: upstream.Body, timeout: 10 * time.Second})
		if err != nil {
			return nil
		}
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(upstream.Body, 8*1024*1024+1))
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return Timeout()
		}
		return NewError("NETWORK", "媒体读取失败")
	}
	if len(data) > 8*1024*1024 {
		return Invalid("媒体资源超过缓冲预算")
	}
	contentType := upstream.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if transform != nil {
		data, contentType, err = m.applyResourceTransform(session, resource, transform, finalURL.String(), contentType, data)
		if err != nil {
			return err
		}
	}
	if resource.kind == "playlist" {
		text := strings.TrimPrefix(string(data), "\ufeff")
		if !strings.HasPrefix(strings.TrimSpace(text), "#EXTM3U") {
			return NewError("UPSTREAM_CHANGED", "响应不是 HLS 清单")
		}
		base, err := m.startMediaServer()
		if err != nil {
			return err
		}
		rewritten, err := rewriteHLS(text, func(raw, kind string) (string, error) {
			childRef, err := url.Parse(raw)
			if err != nil {
				return "", Invalid("HLS 子资源 URL 无效")
			}
			childURL := finalURL.ResolveReference(childRef)
			if _, err := network.Target(childURL.String()); err != nil {
				return "", err
			}
			child := resource
			child.url = childURL.String()
			child.kind = kind
			child.subtitleFormat = nil
			child.credentialOrigin = mustOrigin(child.url)
			idx, err := session.registerResource(child)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%s/hpp/%s/%d?v=%d", base, sessionID, idx, session.version), nil
		})
		if err != nil {
			return err
		}
		data = []byte(rewritten)
		contentType = "application/vnd.apple.mpegurl"
	}
	if resource.subtitleFormat != nil && *resource.subtitleFormat == "srt" {
		data = srtToVTT(data)
		contentType = "text/vtt; charset=utf-8"
	}
	return writeBoundedResponse(w, r, data, contentType)
}

type idleTimeoutReader struct {
	reader  io.Reader
	timeout time.Duration
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		n, err := r.reader.Read(p)
		ch <- result{n, err}
	}()
	select {
	case res := <-ch:
		return res.n, res.err
	case <-time.After(r.timeout):
		return 0, context.DeadlineExceeded
	}
}

func (m *PluginManager) applyResourceTransform(session *mediaSession, resource mediaResource, transform any, finalURL, contentType string, data []byte) ([]byte, string, error) {
	t := toMap(transform)
	if t == nil {
		return data, contentType, nil
	}
	switch t["type"] {
	case "aes-cbc":
		decode := func(key string) ([]byte, error) {
			val, _ := t[key].(string)
			return base64.StdEncoding.DecodeString(val)
		}
		key, err := decode("key")
		if err != nil {
			return nil, "", Invalid("AES 资源参数需要 Base64")
		}
		iv, err := decode("iv")
		if err != nil {
			return nil, "", Invalid("AES 资源参数需要 Base64")
		}
		padding := "pkcs7"
		if p, ok := t["padding"].(string); ok {
			padding = p
		}
		out, err := aesTransform(map[string]any{"mode": "cbc", "padding": padding}, key, iv, data, nil, false)
		if err != nil {
			return nil, "", err
		}
		return out, contentType, nil
	case "plugin":
		params := map[string]any{
			"url": finalURL, "kind": resource.kind, "name": t["name"], "state": t["state"],
			"data": data, "contentType": contentType,
		}
		result, err := m.CallTransfer(resource.provider, "transformResource", FromJSON(params), newUUID())
		if err != nil {
			return nil, "", err
		}
		field, ok := result.Field("data")
		if !ok {
			return nil, "", Internal("变换缺少 data")
		}
		out, err := field.Bytes()
		if err != nil {
			return nil, "", err
		}
		updated := contentType
		if m := toMap(result.JSON()); m != nil {
			if ct, ok := m["contentType"].(string); ok {
				updated = ct
			}
		}
		return out, updated, nil
	default:
		return nil, "", NewError("UNSUPPORTED", "未知资源变换")
	}
}

var hlsURIPattern = regexp.MustCompile(`URI="([^"]*)"`)

func rewriteHLS(text string, rewrite func(raw, kind string) (string, error)) (string, error) {
	var output strings.Builder
	nextPlaylist := false
	lines := strings.Split(text, "\n")
	for idx, line := range lines {
		if idx == len(lines)-1 && line == "" {
			break
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			kind := "segment"
			if strings.HasPrefix(trimmed, "#EXT-X-KEY:") || strings.HasPrefix(trimmed, "#EXT-X-SESSION-KEY:") {
				kind = "key"
			} else if strings.HasPrefix(trimmed, "#EXT-X-MEDIA:") || strings.HasPrefix(trimmed, "#EXT-X-I-FRAME-STREAM-INF:") || strings.HasPrefix(trimmed, "#EXT-X-RENDITION-REPORT:") {
				kind = "playlist"
			}
			last := 0
			for _, match := range hlsURIPattern.FindAllStringSubmatchIndex(line, -1) {
				output.WriteString(line[last:match[2]])
				rewritten, err := rewrite(line[match[2]:match[3]], kind)
				if err != nil {
					return "", err
				}
				output.WriteString(rewritten)
				last = match[3]
			}
			output.WriteString(line[last:])
			if strings.HasPrefix(trimmed, "#EXT-X-STREAM-INF:") {
				nextPlaylist = true
			}
		} else if trimmed != "" {
			kind := "segment"
			if nextPlaylist {
				kind = "playlist"
			}
			rewritten, err := rewrite(trimmed, kind)
			if err != nil {
				return "", err
			}
			output.WriteString(rewritten)
			nextPlaylist = false
		} else {
			output.WriteString(line)
		}
		output.WriteByte('\n')
	}
	return output.String(), nil
}

func parseRangeHeader(header string, size int) (start, end int, ok bool) {
	if !strings.HasPrefix(header, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(header, "bytes=")
	a, b, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, false
	}
	if a == "" {
		suffix, err := strconv.Atoi(b)
		if err != nil || suffix <= 0 || size == 0 {
			return 0, 0, false
		}
		start = size - suffix
		if start < 0 {
			start = 0
		}
		return start, size - 1, true
	}
	start, err := strconv.Atoi(a)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	if b == "" {
		return start, size - 1, true
	}
	end, err = strconv.Atoi(b)
	if err != nil || end < start {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

func writeBoundedResponse(w http.ResponseWriter, r *http.Request, data []byte, contentType string) error {
	size := len(data)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Accept-Ranges", "bytes")
	status := http.StatusOK
	start, end := 0, size
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		s, e, ok := parseRangeHeader(rangeHeader, size)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return nil
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, size))
		start, end = s, e+1
		status = http.StatusPartialContent
	}
	w.Header().Set("Content-Length", strconv.Itoa(end-start))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return nil
	}
	_, err := w.Write(data[start:end])
	return err
}

var srtTimePattern = regexp.MustCompile(`(\d{2}:\d{2}:\d{2}),(\d{3})`)

func srtToVTT(data []byte) []byte {
	text := strings.TrimPrefix(string(data), "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	blocks := strings.Split(text, "\n\n")
	var out strings.Builder
	out.WriteString("WEBVTT\n\n")
	for _, block := range blocks {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		if len(lines) == 0 || strings.TrimSpace(block) == "" {
			continue
		}
		if len(lines) >= 2 && isDigits(strings.TrimSpace(lines[0])) && strings.Contains(lines[1], "-->") {
			lines = lines[1:]
		}
		if len(lines) == 0 || !strings.Contains(lines[0], "-->") {
			continue
		}
		lines[0] = srtTimePattern.ReplaceAllString(lines[0], "$1.$2")
		out.WriteString(strings.Join(lines, "\n"))
		out.WriteString("\n\n")
	}
	return []byte(out.String())
}

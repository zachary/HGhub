package hpp

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Requirement struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type Meta struct {
	ID                string             `json:"id"`
	Name              string             `json:"name"`
	Version           string             `json:"version"`
	Protocol          int                `json:"protocol"`
	Kind              string             `json:"kind"`
	Description       string             `json:"description"`
	Author            string             `json:"author"`
	Homepage          *string            `json:"homepage"`
	UpdateURL         *string            `json:"updateUrl"`
	Matches           []string           `json:"matches"`
	LinkDomains       []string           `json:"linkDomains"`
	DefaultHeaders    map[string]string  `json:"defaultHeaders"`
	Timeouts          map[string]float64 `json:"timeouts"`
	Features          []string           `json:"features"`
	Requires          []Requirement      `json:"requires"`
	AllowInsecureHTTP bool               `json:"allowInsecureHttp"`
	Mature            bool               `json:"mature"`
	Settings          []map[string]any   `json:"settings"`
}

func ParseMeta(v any) (Meta, error) {
	var m Meta
	raw, err := json.Marshal(v)
	if err != nil {
		return m, Invalid("插件元信息无效：" + err.Error())
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, Invalid("插件元信息无效：" + err.Error())
	}
	if m.Kind == "" {
		m.Kind = "source"
	}
	if m.DefaultHeaders == nil {
		m.DefaultHeaders = map[string]string{}
	}
	if m.Timeouts == nil {
		m.Timeouts = map[string]float64{}
	}
	if m.Matches == nil {
		m.Matches = []string{}
	}
	if m.LinkDomains == nil {
		m.LinkDomains = []string{}
	}
	if m.Features == nil {
		m.Features = []string{}
	}
	if m.Requires == nil {
		m.Requires = []Requirement{}
	}
	if m.Settings == nil {
		m.Settings = []map[string]any{}
	}
	if err := m.validate(); err != nil {
		return m, err
	}
	return m, nil
}

func (m Meta) validate() error {
	b := []byte(m.ID)
	if len(b) == 0 || len(b) > 64 {
		return Invalid("插件 ID 格式无效")
	}
	first := b[0]
	if !(first >= 'a' && first <= 'z') && !(first >= '0' && first <= '9') {
		return Invalid("插件 ID 格式无效")
	}
	for _, x := range b {
		if !((x >= 'a' && x <= 'z') || (x >= '0' && x <= '9') || x == '.' || x == '_' || x == '-') {
			return Invalid("插件 ID 格式无效")
		}
	}
	stem := strings.ToUpper(strings.SplitN(m.ID, ".", 2)[0])
	if stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" ||
		(len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '0' && stem[3] <= '9') {
		return Invalid("插件 ID 使用了 Windows 保留名称")
	}
	if strings.HasSuffix(m.ID, ".") || strings.TrimSpace(m.Name) == "" || runeLen(m.Name) > 60 || runeLen(m.Description) > 500 {
		return Invalid("插件名称或简介长度无效")
	}
	if _, err := parseVersion(m.Version); err != nil {
		return err
	}
	if m.Protocol != 1 {
		return NewError("UNSUPPORTED", "不支持该协议主版本")
	}
	if (m.Kind != "source" && m.Kind != "resolver") || (m.Kind == "resolver" && len(m.Matches) == 0) {
		return Invalid("插件类型或解析器 matches 无效")
	}
	keys := map[string]bool{}
	for _, s := range m.Settings {
		k, _ := s["key"].(string)
		if k == "" {
			return Invalid("设置项缺少 key")
		}
		if keys[k] {
			return Invalid("设置项无效或 key 重复")
		}
		keys[k] = true
		if _, ok := s["label"].(string); !ok {
			return Invalid("设置项无效或 key 重复")
		}
		typ, _ := s["type"].(string)
		if !slices.Contains([]string{"text", "password", "switch", "number", "select"}, typ) {
			return Invalid("设置项无效或 key 重复")
		}
		if def, ok := s["default"]; ok {
			if err := validateSetting(s, def); err != nil {
				return err
			}
		}
	}
	for _, v := range m.Timeouts {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return Invalid("调用预算必须为有限数值")
		}
	}
	return nil
}

func parseVersion(raw string) ([3]uint64, error) {
	var out [3]uint64
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return out, Invalid("版本号必须为三段非负整数")
	}
	for i, s := range parts {
		if s == "" || (len(s) > 1 && s[0] == '0') {
			return out, Invalid("版本号格式无效")
		}
		for _, c := range s {
			if c < '0' || c > '9' {
				return out, Invalid("版本号格式无效")
			}
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil || n > 9007199254740991 {
			return out, Invalid("版本号数值过大")
		}
		out[i] = n
	}
	return out, nil
}

func CompareVersions(a, b string) (int, error) {
	va, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	vb, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	for i := range 3 {
		if va[i] < vb[i] {
			return -1, nil
		}
		if va[i] > vb[i] {
			return 1, nil
		}
	}
	return 0, nil
}

func validateSetting(s map[string]any, v any) error {
	typ, _ := s["type"].(string)
	valid := false
	switch typ {
	case "text", "password":
		_, valid = v.(string)
	case "switch":
		_, valid = v.(bool)
	case "number":
		if n, ok := isFiniteNonNegativeAny(v); ok {
			if min, exists := s["min"]; exists {
				if m, ok := asFinite(min); ok && n < m {
					return Invalid("设置值类型、范围或选项无效")
				}
			}
			if max, exists := s["max"]; exists {
				if m, ok := asFinite(max); ok && n > m {
					return Invalid("设置值类型、范围或选项无效")
				}
			}
			valid = true
		}
	case "select":
		if str, ok := v.(string); ok {
			if opts, ok := toSlice(s["options"]); ok {
				for _, opt := range opts {
					om := toMap(opt)
					ov, _ := om["value"].(string)
					if ov == str {
						valid = true
						break
					}
				}
			}
		}
	}
	if !valid {
		return Invalid("设置值类型、范围或选项无效")
	}
	return nil
}

func asFinite(v any) (float64, bool) {
	n := asFloat(v)
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

func isFiniteNonNegativeAny(v any) (float64, bool) {
	n, ok := asFinite(v)
	return n, ok && n >= 0
}

func (m Meta) Budget(method string) time.Duration {
	kind, def, max := "read", 15.0, 30.0
	if method == "transformResource" {
		kind, def, max = "transform", 5.0, 10.0
	} else if method == "media.resolvePlayback" || method == "resolver.resolve" || method == "live.resolve" {
		kind, def, max = "playback", 20.0, 60.0
	} else if method == "auth.submit" {
		kind, def, max = "login", 30.0, 60.0
	}
	secs := def
	if v, ok := m.Timeouts[kind]; ok {
		secs = v
	}
	secs = math.Max(5.0, math.Min(max, secs))
	return time.Duration(secs * float64(time.Second))
}

func ValidateURL(raw string, allowHTTP, external bool) error {
	if len(raw) > 8192 || hasControlChars(raw) {
		return Invalid("资源地址无效")
	}
	if external {
		if idx := strings.Index(raw, "://"); idx > 0 {
			scheme := raw[:idx]
			body := raw[idx+3:]
			if strings.EqualFold(scheme, "ed2k") && strings.HasPrefix(body, "|") && strings.HasSuffix(body, "|/") {
				return nil
			}
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return Invalid("需要绝对资源地址")
	}
	scheme := strings.ToLower(u.Scheme)
	valid := false
	if external {
		valid = slices.Contains([]string{"http", "https", "magnet", "ed2k", "rtsp", "rtmp"}, scheme)
	} else {
		valid = scheme == "https" || (allowHTTP && scheme == "http")
	}
	if !valid || u.User != nil {
		return Invalid("资源地址协议或认证信息不合法")
	}
	return nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
	}
	return false
}

func originOf(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", Invalid("URL 无效")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	hostPart := host
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		hostPart = "[" + host + "]"
	}
	if port != "" {
		hostPart += ":" + port
	}
	return scheme + "://" + hostPart, nil
}

func objectOf(v any) (map[string]any, error) {
	o := toMap(v)
	if o == nil {
		return nil, Internal("插件返回值必须为对象")
	}
	return o, nil
}

func requiredStr(o map[string]any, key string) (string, error) {
	s, ok := o[key].(string)
	if !ok || s == "" {
		return "", Internal("返回值缺少 " + key)
	}
	return s, nil
}

func requireID(o map[string]any, key string) error {
	s, err := requiredStr(o, key)
	if err != nil {
		return err
	}
	if len(s) > 256 {
		return Internal(key + " 超长")
	}
	return nil
}

func keepKeys(o map[string]any, keys ...string) {
	for k := range o {
		if !slices.Contains(keys, k) {
			delete(o, k)
		}
	}
}

func clampText(o map[string]any, key string, max int) error {
	v, ok := o[key]
	if !ok {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return Internal(key + " 必须为文本")
	}
	o[key] = takeRunes(s, max)
	return nil
}

func listApply(v any, max int, fn func(any) (any, error)) ([]any, error) {
	arr, ok := toSlice(v)
	if !ok {
		return nil, Internal("返回值应为数组")
	}
	out := make([]any, 0, min(len(arr), max))
	for i, item := range arr {
		if i >= max {
			break
		}
		if parsed, err := fn(item); err == nil {
			out = append(out, parsed)
		}
	}
	return out, nil
}

func validateMediaItem(v any, http bool) (any, error) {
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	if err := requireID(o, "id"); err != nil {
		return nil, err
	}
	if _, err := requiredStr(o, "title"); err != nil {
		return nil, err
	}
	keepKeys(o, "id", "title", "type", "cover", "backdrop", "description", "tags", "score", "year",
		"status", "episodeCount", "totalEpisodes", "durationSec", "stats", "author", "publishedAt",
		"updatedAt", "badge", "entryEpisodeId")
	for _, k := range []string{"title", "badge", "description"} {
		max := 200
		if k == "badge" {
			max = 8
		} else if k == "description" {
			max = 5000
		}
		if err := clampText(o, k, max); err != nil {
			return nil, err
		}
	}
	if v, ok := o["tags"]; ok {
		tags, err := listApply(v, 100, func(item any) (any, error) {
			s, ok := item.(string)
			if !ok {
				return nil, Internal("tags 必须为文本")
			}
			return takeRunes(s, 60), nil
		})
		if err != nil {
			return nil, err
		}
		o["tags"] = tags
	}
	for _, k := range []string{"score", "durationSec"} {
		if v, ok := o[k]; ok {
			if _, ok := isFiniteNonNegativeAny(v); !ok {
				return nil, Internal(k + " 必须为非负数")
			}
		}
	}
	if v, ok := o["author"]; ok {
		a, err := objectOf(v)
		if err != nil {
			return nil, err
		}
		if err := requireID(a, "id"); err != nil {
			return nil, err
		}
		if _, err := requiredStr(a, "name"); err != nil {
			return nil, err
		}
		_ = clampText(a, "name", 200)
		_ = clampText(a, "description", 5000)
		if avatar, ok := a["avatar"]; ok {
			res, err := validateResource(avatar, http)
			if err != nil {
				return nil, err
			}
			a["avatar"] = res
		}
		if f, ok := a["followers"]; ok {
			if !isNonNegativeInt(f) {
				return nil, Internal("followers 必须为非负整数")
			}
		}
		keepKeys(a, "id", "name", "description", "avatar", "followers")
		o["author"] = a
	}
	if v, ok := o["stats"]; ok {
		stats, err := objectOf(v)
		if err != nil {
			return nil, err
		}
		keepKeys(stats, "plays", "hot", "likes", "favorites", "comments")
		for _, sv := range stats {
			if !isNonNegativeInt(sv) {
				return nil, Internal("stats 必须为非负整数")
			}
		}
		o["stats"] = stats
	}
	if _, ok := o["entryEpisodeId"]; ok {
		if err := requireID(o, "entryEpisodeId"); err != nil {
			return nil, err
		}
	}
	if st, ok := o["status"]; ok {
		ss, _ := st.(string)
		if !slices.Contains([]string{"ongoing", "finished", "upcoming"}, ss) {
			return nil, Internal("status 无效")
		}
	}
	for _, k := range []string{"cover", "backdrop"} {
		if v, ok := o[k]; ok {
			res, err := validateResource(v, http)
			if err != nil {
				return nil, err
			}
			o[k] = res
		}
	}
	for _, k := range []string{"year", "episodeCount", "totalEpisodes", "publishedAt", "updatedAt"} {
		if v, ok := o[k]; ok {
			if !isNonNegativeInt(v) {
				return nil, Internal(k + " 必须为非负整数")
			}
		}
	}
	if v, ok := o["type"]; ok {
		s, _ := v.(string)
		if !slices.Contains([]string{"movie", "series", "anime", "variety", "documentary", "short", "live", "other"}, s) {
			o["type"] = "other"
		}
	}
	return o, nil
}

func validateResource(v any, http bool) (any, error) {
	if s, ok := v.(string); ok {
		if err := ValidateURL(s, http, false); err != nil {
			return nil, err
		}
		return v, nil
	}
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	raw, err := requiredStr(o, "url")
	if err != nil {
		return nil, err
	}
	if err := ValidateURL(raw, http, false); err != nil {
		return nil, err
	}
	keepKeys(o, "url", "headers", "transform")
	return o, nil
}

func validateEpisode(v any, http bool) (any, error) {
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	if err := requireID(o, "id"); err != nil {
		return nil, err
	}
	if !isPositiveInt(o["index"]) {
		return nil, Internal("分集 index 必须为正整数")
	}
	keepKeys(o, "id", "index", "season", "episodeNumber", "label", "title", "durationSec",
		"airDate", "thumbnail", "locked", "lockReason")
	if v, ok := o["thumbnail"]; ok {
		res, err := validateResource(v, http)
		if err != nil {
			return nil, err
		}
		o["thumbnail"] = res
	}
	for _, k := range []string{"season", "airDate"} {
		if v, ok := o[k]; ok && !isNonNegativeInt(v) {
			return nil, Internal(k + " 必须为非负整数")
		}
	}
	for _, k := range []string{"episodeNumber", "durationSec"} {
		if v, ok := o[k]; ok {
			if _, ok := isFiniteNonNegativeAny(v); !ok {
				return nil, Internal(k + " 必须为非负数")
			}
		}
	}
	for _, k := range []string{"label", "title", "lockReason"} {
		_ = clampText(o, k, 200)
	}
	if v, ok := o["locked"]; ok {
		if _, ok := v.(bool); !ok {
			return nil, Internal("locked 必须为布尔值")
		}
	}
	return o, nil
}

func validatePlayback(v any, http, resolver bool) (any, error) {
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	streamsRaw := o["streams"]
	delete(o, "streams")
	streams, err := listApply(streamsRaw, 16, func(item any) (any, error) {
		s, err := objectOf(item)
		if err != nil {
			return nil, err
		}
		kind, _ := s["kind"].(string)
		if kind == "" {
			kind = "media"
		}
		if !slices.Contains([]string{"media", "page", "external"}, kind) || (resolver && kind == "page") {
			return nil, Internal("无效流类型或递归解析")
		}
		raw, err := requiredStr(s, "url")
		if err != nil {
			return nil, err
		}
		if err := ValidateURL(raw, http, kind == "external"); err != nil {
			return nil, err
		}
		if kind == "media" {
			format, _ := s["format"].(string)
			if !slices.Contains([]string{"hls", "progressive", "dash"}, format) {
				return nil, Internal("直接流缺少 format")
			}
		}
		for _, key := range []string{"label", "serverId", "resolverId"} {
			max := 256
			if key == "label" {
				max = 200
			}
			if err := clampText(s, key, max); err != nil {
				return nil, err
			}
		}
		if ext, ok := s["external"]; ok {
			hint, err := objectOf(ext)
			if err != nil {
				return nil, err
			}
			_ = clampText(hint, "app", 200)
			_ = clampText(hint, "mime", 200)
			keepKeys(hint, "app", "mime")
			s["external"] = hint
		}
		for _, key := range []string{"height", "bitrate"} {
			if val, ok := s[key]; ok && !isPositiveInt(val) {
				return nil, Internal(key + " 必须为正整数")
			}
		}
		if codec, ok := s["codec"]; ok {
			cs, _ := codec.(string)
			if !slices.Contains([]string{"h264", "hevc", "av1"}, cs) {
				return nil, Internal("无效视频编码")
			}
		}
		keepKeys(s, "url", "kind", "format", "codec", "label", "height", "bitrate", "serverId",
			"live", "headers", "resolverId", "transforms", "external")
		return s, nil
	})
	if err != nil {
		return nil, err
	}
	if len(streams) == 0 {
		return nil, Internal("没有合法可播放流")
	}
	o["streams"] = streams
	keepKeys(o, "streams", "servers", "subtitles", "expiresAt", "durationSec", "resumeSec", "skip")
	if v, ok := o["servers"]; ok {
		servers, err := listApply(v, 20, func(item any) (any, error) {
			s, err := objectOf(item)
			if err != nil {
				return nil, err
			}
			if err := requireID(s, "id"); err != nil {
				return nil, err
			}
			_ = clampText(s, "label", 200)
			keepKeys(s, "id", "label")
			return s, nil
		})
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		unique := make([]any, 0, len(servers))
		for _, item := range servers {
			sm := item.(map[string]any)
			raw, _ := json.Marshal(sm["id"])
			if seen[string(raw)] {
				continue
			}
			seen[string(raw)] = true
			unique = append(unique, item)
		}
		o["servers"] = unique
	}
	if v, ok := o["subtitles"]; ok {
		subs, err := listApply(v, 32, func(item any) (any, error) {
			s, err := objectOf(item)
			if err != nil {
				return nil, err
			}
			raw, err := requiredStr(s, "url")
			if err != nil {
				return nil, err
			}
			if err := ValidateURL(raw, http, false); err != nil {
				return nil, err
			}
			keepKeys(s, "url", "format", "language", "label", "default", "headers")
			return s, nil
		})
		if err != nil {
			return nil, err
		}
		o["subtitles"] = subs
	}
	return o, nil
}

func ValidateResult(method string, v any, allowHTTP bool) (any, error) {
	warnings := []string{}
	out, err := ValidateResultWithWarnings(method, v, allowHTTP, &warnings)
	return out, err
}

func ValidateResultWithWarnings(method string, v any, allowHTTP bool, warnings *[]string) (any, error) {
	if formsSupports(method) {
		return validateFormResult(method, v, allowHTTP, warnings)
	}
	if contentSupports(method) {
		return validateContentResult(method, v, allowHTTP, warnings)
	}
	switch method {
	case "media.getDetail":
		o, err := objectOf(v)
		if err != nil {
			return nil, err
		}
		playlistsRaw := o["playlists"]
		delete(o, "playlists")
		playlists, err := listApply(playlistsRaw, 20, func(item any) (any, error) {
			p, err := objectOf(item)
			if err != nil {
				return nil, err
			}
			if err := requireID(p, "id"); err != nil {
				return nil, err
			}
			epsRaw := p["episodes"]
			delete(p, "episodes")
			eps, err := listApply(epsRaw, 5000, func(e any) (any, error) { return validateEpisode(e, allowHTTP) })
			if err != nil {
				return nil, err
			}
			p["episodes"] = eps
			keepKeys(p, "id", "label", "kind", "episodes", "next")
			return p, nil
		})
		if err != nil {
			return nil, err
		}
		if len(playlists) == 0 {
			return nil, Internal("详情缺少合法播放列表")
		}
		itemAny, err := validateMediaItem(v, allowHTTP)
		if err != nil {
			return nil, err
		}
		item := itemAny.(map[string]any)
		item["playlists"] = playlists
		if v, ok := o["seasons"]; ok {
			seasons, err := listApply(v, 100, func(item any) (any, error) {
				s, err := objectOf(item)
				if err != nil {
					return nil, err
				}
				if _, ok := s["number"].(float64); !ok {
					if _, ok := s["number"].(int); !ok {
						return nil, Internal("season.number 无效")
					}
				}
				if _, err := requiredStr(s, "label"); err != nil {
					return nil, err
				}
				_ = clampText(s, "label", 200)
				keepKeys(s, "number", "label")
				return s, nil
			})
			if err != nil {
				return nil, err
			}
			item["seasons"] = seasons
		}
		if v, ok := o["related"]; ok {
			related, err := listApply(v, 100, func(i any) (any, error) { return validateMediaItem(i, allowHTTP) })
			if err != nil {
				return nil, err
			}
			item["related"] = related
		}
		if v, ok := o["interaction"]; ok {
			inter, err := validateInteraction(v)
			if err != nil {
				return nil, err
			}
			item["interaction"] = inter
		}
		for _, k := range []string{"people", "trailers"} {
			if v, ok := o[k]; ok {
				item[k] = v
			}
		}
		return item, nil
	case "search.search", "feed.list", "home.listSection", "catalog.list", "media.listEpisodes":
		o, err := objectOf(v)
		if err != nil {
			return nil, err
		}
		itemsRaw := o["items"]
		delete(o, "items")
		items, err := listApply(itemsRaw, 100, func(i any) (any, error) {
			if method == "media.listEpisodes" {
				return validateEpisode(i, allowHTTP)
			}
			return validateMediaItem(i, allowHTTP)
		})
		if err != nil {
			return nil, err
		}
		keepKeys(o, "next", "total")
		if n, ok := o["next"]; ok && n != nil {
			if _, ok := n.(string); !ok {
				return nil, Internal("next 必须为字符串或 null")
			}
		}
		o["items"] = items
		return o, nil
	case "media.resolvePlayback", "resolver.resolve", "live.resolve":
		return validatePlayback(v, allowHTTP, method == "resolver.resolve")
	case "endpoints.list":
		list, err := listApply(v, 100, func(item any) (any, error) {
			o, err := objectOf(item)
			if err != nil {
				return nil, err
			}
			if err := requireID(o, "id"); err != nil {
				return nil, err
			}
			raw, err := requiredStr(o, "url")
			if err != nil {
				return nil, err
			}
			if err := ValidateURL(raw, allowHTTP, false); err != nil {
				return nil, err
			}
			u, err := url.Parse(raw)
			if err != nil {
				return nil, err
			}
			if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
				return nil, Internal("线路必须为纯 origin")
			}
			origin, err := originOf(raw)
			if err != nil {
				return nil, err
			}
			o["url"] = origin
			keepKeys(o, "id", "label", "url")
			return o, nil
		})
		if err != nil {
			return nil, err
		}
		ids, urls := map[string]bool{}, map[string]bool{}
		for _, item := range list {
			o := item.(map[string]any)
			rawID, _ := json.Marshal(o["id"])
			rawURL, _ := json.Marshal(o["url"])
			if ids[string(rawID)] || urls[string(rawURL)] {
				return nil, Internal("线路 ID 或 origin 重复")
			}
			ids[string(rawID)] = true
			urls[string(rawURL)] = true
		}
		return list, nil
	case "media.matchUrl":
		if v == nil {
			return v, nil
		}
		o, err := objectOf(v)
		if err != nil {
			return nil, err
		}
		if err := requireID(o, "mediaId"); err != nil {
			return nil, err
		}
		keepKeys(o, "mediaId", "episodeId")
		return o, nil
	case "search.suggest", "search.trending":
		return listApply(v, 100, func(item any) (any, error) {
			s, ok := item.(string)
			if !ok {
				return nil, Internal("联想应为字符串")
			}
			return takeRunes(s, 200), nil
		})
	default:
		return nil, NewError("UNSUPPORTED", fmt.Sprintf("尚未实现该返回类型校验：%s", method))
	}
}

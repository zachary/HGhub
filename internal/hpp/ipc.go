package hpp

import (
	"encoding/json"
	"strings"
)

func ipcText(p map[string]any, key string) (string, error) {
	s, ok := p[key].(string)
	if !ok {
		return "", Invalid("缺少 " + key)
	}
	return s, nil
}

func streamIndexParam(p map[string]any, key string) (int, error) {
	raw, exists := p[key]
	if !exists || raw == nil {
		return 0, nil
	}
	f := asFloat(raw)
	if f != f || f != float64(int(f)) || f < 0 || f >= 16 {
		return 0, Invalid(key + " 必须为 0 至 15 的整数")
	}
	return int(f), nil
}

func parseMediaCapabilities(p map[string]any) (MediaCapabilities, error) {
	raw, err := json.Marshal(map[string]any{"codecs": p["codecs"], "formats": p["formats"]})
	if err != nil {
		return MediaCapabilities{}, Invalid("播放能力格式无效")
	}
	var caps MediaCapabilities
	if err := json.Unmarshal(raw, &caps); err != nil {
		return MediaCapabilities{}, Invalid("播放能力格式无效")
	}
	if caps.Codecs == nil {
		caps.Codecs = []string{}
	}
	if caps.Formats == nil {
		caps.Formats = []string{}
	}
	return caps, nil
}

func Dispatch(manager *PluginManager, action string, params map[string]any) (any, error) {
	if params == nil {
		params = map[string]any{}
	}
	p := params
	if libAction, ok := strings.CutPrefix(action, "library."); ok {
		return manager.library.Operation(libAction, p)
	}
	switch action {
	case "host.media.configure":
		caps, err := parseMediaCapabilities(p)
		if err != nil {
			return nil, err
		}
		changed, err := manager.ConfigureMedia(caps)
		if err != nil {
			return nil, err
		}
		return map[string]any{"changed": changed}, nil
	case "proxy.get":
		return GetProxy(), nil
	case "proxy.set":
		mode, err := ipcText(p, "mode")
		if err != nil {
			return nil, err
		}
		url, _ := p["url"].(string)
		result, err := SetProxy(mode, url)
		if err != nil {
			return nil, Invalid(err.Error())
		}
		return result, nil
	case "proxy.test":
		mode, err := ipcText(p, "mode")
		if err != nil {
			return nil, err
		}
		url, _ := p["url"].(string)
		target, err := ipcText(p, "target")
		if err != nil {
			return nil, err
		}
		result, err := ProbeProxy(mode, url, target)
		if err != nil {
			return nil, Invalid(err.Error())
		}
		return result, nil
	case "list":
		return manager.List()
	case "updates.state":
		return manager.RefreshUpdateState()
	case "updates.policy.set":
		policy := UpdatePolicy{}
		checkRaw, okCheck := p["checkOnStartup"].(bool)
		autoRaw, okAuto := p["autoInstall"].(bool)
		if !okCheck || !okAuto {
			return nil, Invalid("更新偏好必须包含 checkOnStartup 与 autoInstall 布尔值")
		}
		policy.CheckOnStartup = checkRaw
		policy.AutoInstall = autoRaw
		return manager.UpdatePolicySet(policy)
	case "updates.startup":
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.StartupUpdates(requestID)
	case "updates.tick":
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.ApplyPendingUpdates(nil, requestID, true)
	case "updates.install":
		idsRaw, ok := toSlice(p["ids"])
		if !ok {
			return nil, Invalid("缺少 ids 数组")
		}
		ids := make([]string, 0, len(idsRaw))
		for _, item := range idsRaw {
			s, ok := item.(string)
			if !ok {
				return nil, Invalid("缺少 ids 数组")
			}
			ids = append(ids, s)
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.ApplyPendingUpdates(ids, requestID, false)
	case "updates.dismiss":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		return manager.DismissUpdate(id)
	case "subscriptions.save":
		token, err := ipcText(p, "token")
		if err != nil {
			return nil, err
		}
		location, err := ipcText(p, "location")
		if err != nil {
			return nil, err
		}
		return manager.SubscriptionSave(token, location)
	case "subscriptions.remove":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		return manager.SubscriptionRemove(id)
	case "subscriptions.refresh":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.SubscriptionRefresh(id, requestID)
	case "resolver.preferences.get":
		return manager.resolverPreferences.Get(), nil
	case "resolver.preferences.set":
		host, err := ipcText(p, "host")
		if err != nil {
			return nil, err
		}
		var pluginID *string
		switch v := p["pluginId"].(type) {
		case nil:
		case string:
			pluginID = &v
		default:
			return nil, Invalid("pluginId 必须为解析器 ID 或 null")
		}
		if pluginID != nil {
			pl, err := manager.getPlugin(*pluginID)
			if err != nil {
				return nil, Invalid("只能记住当前可用的解析器")
			}
			pl.mu.Lock()
			info := infoLocked(pl)
			kind := pl.entry.Meta.Kind
			pl.mu.Unlock()
			if kind != "resolver" || !info.Enabled || !(info.Status == "ready" || info.Status == "unloaded") {
				return nil, Invalid("只能记住当前可用的解析器")
			}
		}
		if err := manager.resolverPreferences.Set(host, pluginID); err != nil {
			return nil, err
		}
		return nil, nil
	case "resolver.preferences.clear":
		if err := manager.resolverPreferences.Clear(); err != nil {
			return nil, err
		}
		return nil, nil
	case "distribution.preview":
		locationsRaw, ok := toSlice(p["locations"])
		if !ok {
			return nil, Invalid("缺少 locations 数组")
		}
		locations := make([]string, 0, len(locationsRaw))
		for _, item := range locationsRaw {
			s, ok := item.(string)
			if !ok {
				return nil, Invalid("缺少 locations 数组")
			}
			locations = append(locations, s)
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.PreviewImport(locations, requestID)
	case "distribution.apply":
		token, err := ipcText(p, "token")
		if err != nil {
			return nil, err
		}
		selectedRaw, ok := toSlice(p["selected"])
		if !ok {
			return nil, Invalid("缺少 selected 数组")
		}
		selected := make([]string, 0, len(selectedRaw))
		for _, item := range selectedRaw {
			s, ok := item.(string)
			if !ok {
				return nil, Invalid("缺少 selected 数组")
			}
			selected = append(selected, s)
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.ApplyImport(token, selected, boolArg(p, "allowDowngrade", false), boolArg(p, "installOnly", false), requestID)
	case "distribution.discard":
		token, err := ipcText(p, "token")
		if err != nil {
			return nil, err
		}
		manager.DiscardImport(token)
		return nil, nil
	case "updates.check":
		idsRaw, ok := toSlice(p["ids"])
		if !ok {
			return nil, Invalid("缺少 ids 数组")
		}
		ids := make([]string, 0, len(idsRaw))
		for _, item := range idsRaw {
			s, ok := item.(string)
			if !ok {
				return nil, Invalid("缺少 ids 数组")
			}
			ids = append(ids, s)
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.CheckUpdates(ids, requestID)
	case "restore":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		return manager.RestorePrevious(id)
	case "import":
		code, err := ipcText(p, "code")
		if err != nil {
			return nil, err
		}
		var source *string
		if s, ok := p["source"].(string); ok {
			source = &s
		}
		return manager.ImportCodeMode(code, source, boolArg(p, "allowDowngrade", false), boolArg(p, "installOnly", false))
	case "enable":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		enabled, ok := p["enabled"].(bool)
		if !ok {
			return nil, Invalid("缺少 enabled")
		}
		return manager.SetEnabled(id, enabled)
	case "retry":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		return manager.Retry(id)
	case "remove":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		if err := manager.Remove(id); err != nil {
			return nil, err
		}
		return nil, nil
	case "settings.get":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		return manager.SettingsGet(id)
	case "settings.set":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		key, err := ipcText(p, "key")
		if err != nil {
			return nil, err
		}
		return manager.SettingsSet(id, key, p["value"])
	case "endpoint.list":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.EndpointList(id, boolArg(p, "refresh", false), requestID)
	case "endpoint.probe":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.EndpointProbe(id, requestID)
	case "endpoint.set":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		endpointID, err := ipcText(p, "endpointId")
		if err != nil {
			return nil, err
		}
		return manager.EndpointSet(id, endpointID)
	case "logs":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		return manager.Logs(id)
	case "form.actions":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		target, err := ipcText(p, "target")
		if err != nil {
			return nil, err
		}
		var method string
		switch target {
		case "auth":
			method = "auth.getMethods"
		case "ui":
			method = "ui.getActions"
		default:
			return nil, Invalid("未知表单目标")
		}
		return manager.Call(id, method, map[string]any{}, requestID)
	case "form.submit":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		target := toMap(p["target"])
		if target == nil {
			return nil, Invalid("缺少表单目标")
		}
		kind, err := ipcText(target, "kind")
		if err != nil {
			return nil, Invalid("未知表单目标")
		}
		var method, key string
		switch kind {
		case "auth":
			method, key = "auth.submit", "methodId"
		case "ui":
			method, key = "ui.submit", "actionId"
		default:
			return nil, Invalid("未知表单目标")
		}
		targetID, err := ipcText(target, "id")
		if err != nil {
			return nil, err
		}
		args := map[string]any{key: targetID, "values": p["values"]}
		result, err := manager.callScoped(id, method, FromJSON(args), requestID, method == "auth.submit")
		if err != nil {
			return nil, err
		}
		return result.JSON(), nil
	case "call":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		method, err := ipcText(p, "method")
		if err != nil {
			return nil, err
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.Call(id, method, p["args"], requestID)
	case "cancel":
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		manager.Cancel(requestID)
		return nil, nil
	case "media.prepare", "live.prepare", "article.prepare":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		method := "media.resolvePlayback"
		if action == "live.prepare" {
			method = "live.resolve"
		} else if action == "article.prepare" {
			method = "articles.getDetail"
		}
		streamIndex, err := streamIndexParam(p, "streamIndex")
		if err != nil {
			return nil, err
		}
		resolverStreamIndex, err := streamIndexParam(p, "resolverStreamIndex")
		if err != nil {
			return nil, err
		}
		selection := PlaybackSelection{StreamIndex: streamIndex, ResolverStreamIndex: resolverStreamIndex}
		if rid, ok := p["resolverId"].(string); ok {
			selection.ResolverID = &rid
		}
		if host, ok := p["resolverHost"].(string); ok {
			selection.ResolverHost = &host
		}
		if raw, exists := p["resolverServers"]; exists && raw != nil {
			serversRaw, ok := raw.(map[string]any)
			if !ok {
				return nil, Invalid("resolverServers 必须为插件 ID 到线路 ID 的对象")
			}
			selection.ResolverServers = map[string]string{}
			for k, v := range serversRaw {
				s, ok := v.(string)
				if !ok {
					return nil, Invalid("resolverServers 必须为插件 ID 到线路 ID 的对象")
				}
				selection.ResolverServers[k] = s
			}
		}
		args := toMap(p["args"])
		if args == nil {
			args = map[string]any{}
		}
		return manager.PrepareContentSelected(id, method, args, selection, requestID)
	case "media.refresh":
		sessionID, err := ipcText(p, "sessionId")
		if err != nil {
			return nil, err
		}
		versionRaw, ok := isFiniteNonNegativeAny(p["version"])
		if !ok {
			return nil, Invalid("缺少媒体版本")
		}
		requestID, err := ipcText(p, "requestId")
		if err != nil {
			return nil, err
		}
		return manager.RefreshMedia(sessionID, uint64(versionRaw), requestID)
	case "media.preload":
		sessionID, err := ipcText(p, "sessionId")
		if err != nil {
			return nil, err
		}
		position, _ := isFiniteNonNegativeAny(p["positionSec"])
		return manager.PreloadMedia(sessionID, position)
	case "media.preload.cancel":
		sessionID, err := ipcText(p, "sessionId")
		if err != nil {
			return nil, err
		}
		manager.CancelPreload(sessionID)
		return nil, nil
	case "media.release":
		sessionID, err := ipcText(p, "sessionId")
		if err != nil {
			return nil, err
		}
		manager.ReleaseMedia(sessionID)
		return nil, nil
	case "media.activity":
		sessionID, err := ipcText(p, "sessionId")
		if err != nil {
			return nil, err
		}
		playing, ok := p["playing"].(bool)
		if !ok {
			return nil, Invalid("缺少 playing")
		}
		var version *uint64
		if raw, exists := p["version"]; exists && raw != nil {
			if f, ok := isFiniteNonNegativeAny(raw); ok {
				v := uint64(f)
				version = &v
			}
		}
		if err := manager.MediaActivity(sessionID, playing, version); err != nil {
			return nil, err
		}
		return nil, nil
	case "assets.prepare":
		id, err := ipcText(p, "id")
		if err != nil {
			return nil, err
		}
		assets, ok := toSlice(p["assets"])
		if !ok {
			return nil, Invalid("缺少 assets")
		}
		return manager.PrepareAssets(id, assets)
	default:
		return nil, NewError("UNSUPPORTED", "未知插件管理操作")
	}
}

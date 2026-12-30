package hpp

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"sync"
)

type libraryData struct {
	Entries      map[string]any      `json:"entries"`
	Progress     map[string]any      `json:"progress"`
	Associations map[string][]string `json:"associations"`
}

type Library struct {
	path string
	mu   sync.Mutex
	data libraryData
}

func openLibrary(path string) (*Library, error) {
	data := libraryData{Entries: map[string]any{}, Progress: map[string]any{}, Associations: map[string][]string{}}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, Internal("本地片库损坏，原文件已保留")
		}
		if data.Entries == nil {
			data.Entries = map[string]any{}
		}
		if data.Progress == nil {
			data.Progress = map[string]any{}
		}
		if data.Associations == nil {
			data.Associations = map[string][]string{}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return &Library{path: path, data: data}, nil
}

func libraryKey(parts []any) string {
	raw, _ := json.Marshal(parts)
	return string(raw)
}

func libIdent(v any, k string) (string, error) {
	o := toMap(v)
	if o == nil {
		return "", Invalid(k + " 标识无效")
	}
	s, ok := o[k].(string)
	if !ok || s == "" || len(s) > 256 {
		return "", Invalid(k + " 标识无效")
	}
	return s, nil
}

func libFlag(v any, k string) (*bool, error) {
	o := toMap(v)
	if o == nil {
		return nil, nil
	}
	raw, ok := o[k]
	if !ok {
		return nil, nil
	}
	b, ok := raw.(bool)
	if !ok {
		return nil, Invalid(k + " 必须为布尔值")
	}
	return &b, nil
}

func progressKey(p any) (string, error) {
	o := toMap(p)
	plugin, err := libIdent(p, "pluginId")
	if err != nil {
		return "", err
	}
	media, err := libIdent(p, "mediaId")
	if err != nil {
		return "", err
	}
	episode, err := libIdent(p, "episodeId")
	if err != nil {
		return "", err
	}
	var playlist any
	if _, ok := o["playlistId"]; ok {
		playlist, err = libIdent(p, "playlistId")
		if err != nil {
			return "", err
		}
	}
	return libraryKey([]any{plugin, media, playlist, episode}), nil
}

func cloneData(d libraryData) libraryData {
	return libraryData{
		Entries:      cloneJSON(d.Entries).(map[string]any),
		Progress:     cloneJSON(d.Progress).(map[string]any),
		Associations: cloneAssoc(d.Associations),
	}
}

func cloneAssoc(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func (l *Library) Operation(action string, p any) (any, error) {
	pm := toMap(p)
	if pm == nil {
		pm = map[string]any{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	data := cloneData(l.data)
	var out any
	switch action {
	case "list":
		entries := data.Entries
		progressKeys := make([]string, 0, len(data.Progress))
		for k := range data.Progress {
			progressKeys = append(progressKeys, k)
		}
		sort.Strings(progressKeys)
		for _, pk := range progressKeys {
			progress := toMap(data.Progress[pk])
			plugin, _ := progress["pluginId"].(string)
			media, _ := progress["mediaId"].(string)
			entry := toMap(entries[libraryKey([]any{plugin, media})])
			if entry == nil {
				continue
			}
			arr, _ := toSlice(entry["episodeProgress"])
			arr = append(arr, map[string]any{
				"playlistId": progress["playlistId"],
				"episodeId":  progress["episodeId"],
				"completed":  progress["completed"] == true,
			})
			entry["episodeProgress"] = arr
		}
		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		list := make([]any, 0, len(keys))
		for _, k := range keys {
			list = append(list, entries[k])
		}
		return list, nil
	case "get":
		plugin, err := libIdent(p, "pluginId")
		if err != nil {
			return nil, err
		}
		media, err := libIdent(p, "mediaId")
		if err != nil {
			return nil, err
		}
		if v, ok := data.Entries[libraryKey([]any{plugin, media})]; ok {
			return v, nil
		}
		return nil, nil
	case "sources.get":
		plugin, err := libIdent(p, "pluginId")
		if err != nil {
			return nil, err
		}
		media, err := libIdent(p, "mediaId")
		if err != nil {
			return nil, err
		}
		k := libraryKey([]any{plugin, media})
		var out []any
		for _, other := range data.Associations[k] {
			if other == k {
				continue
			}
			if e, ok := data.Entries[other]; ok {
				out = append(out, e)
			}
		}
		if out == nil {
			out = []any{}
		}
		return out, nil
	case "sources.link":
		type side struct {
			key    string
			plugin string
			item   map[string]any
		}
		parse := func(name string) (side, error) {
			sv := pm[name]
			plugin, err := libIdent(sv, "pluginId")
			if err != nil {
				return side{}, Invalid(name + " 片库条目无效")
			}
			itemRaw := toMap(sv)["item"]
			itemValid, err := validateMediaItem(itemRaw, true)
			if err != nil {
				return side{}, Invalid(name + " 片库条目无效")
			}
			item := itemValid.(map[string]any)
			id, err := libIdent(itemRaw, "id")
			if err != nil {
				return side{}, Invalid(name + " 片库条目无效")
			}
			return side{key: libraryKey([]any{plugin, id}), plugin: plugin, item: item}, nil
		}
		from, err := parse("from")
		if err != nil {
			return nil, err
		}
		to, err := parse("to")
		if err != nil {
			return nil, err
		}
		if from.key == to.key {
			return nil, Invalid("不能关联同一个来源条目")
		}
		groupSet := map[string]bool{from.key: true, to.key: true}
		for _, k := range []string{from.key, to.key} {
			for _, existing := range data.Associations[k] {
				groupSet[existing] = true
			}
		}
		group := make([]string, 0, len(groupSet))
		for k := range groupSet {
			group = append(group, k)
		}
		sort.Strings(group)
		for _, s := range []side{from, to} {
			entry, ok := data.Entries[s.key].(map[string]any)
			if !ok {
				entry = map[string]any{
					"pluginId": s.plugin, "mediaId": s.item["id"], "favorite": false,
					"tracking": false, "updatedAt": nowMS(),
				}
			}
			entry["item"] = s.item
			data.Entries[s.key] = entry
		}
		for _, k := range group {
			data.Associations[k] = append([]string(nil), group...)
		}
		out = nil
	case "put":
		plugin, err := libIdent(p, "pluginId")
		if err != nil {
			return nil, err
		}
		itemValid, err := validateMediaItem(pm["item"], true)
		if err != nil {
			return nil, Invalid("片库条目无效")
		}
		item := itemValid.(map[string]any)
		id, err := libIdent(pm["item"], "id")
		if err != nil {
			return nil, Invalid("片库条目无效")
		}
		k := libraryKey([]any{plugin, id})
		entry, ok := data.Entries[k].(map[string]any)
		if !ok {
			entry = map[string]any{
				"pluginId": plugin, "mediaId": id, "favorite": false, "tracking": false, "updatedAt": nowMS(),
			}
		}
		entry["item"] = item
		entry["updatedAt"] = nowMS()
		for _, f := range []string{"favorite", "tracking"} {
			if flag, err := libFlag(p, f); err != nil {
				return nil, err
			} else if flag != nil {
				entry[f] = *flag
			}
		}
		if lv, ok := pm["latestLabel"]; ok {
			s, ok := lv.(string)
			if !ok {
				return nil, Invalid("latestLabel 必须为文本")
			}
			entry["latestLabel"] = takeRunes(s, 200)
		}
		data.Entries[k] = entry
		out = entry
	case "progress.set":
		plugin, err := libIdent(p, "pluginId")
		if err != nil {
			return nil, err
		}
		media, err := libIdent(p, "mediaId")
		if err != nil {
			return nil, err
		}
		var playlist any
		if _, ok := pm["playlistId"]; ok {
			playlist, err = libIdent(p, "playlistId")
			if err != nil {
				return nil, err
			}
		}
		episode, err := libIdent(p, "episodeId")
		if err != nil {
			return nil, err
		}
		if _, ok := pm["positionSec"]; !ok {
			return nil, Invalid("positionSec 必须为非负秒数")
		}
		if _, ok := isFiniteNonNegativeAny(pm["positionSec"]); !ok {
			return nil, Invalid("positionSec 必须为非负秒数")
		}
		if _, ok := pm["durationSec"]; ok {
			if _, ok := isFiniteNonNegativeAny(pm["durationSec"]); !ok {
				return nil, Invalid("durationSec 必须为非负秒数")
			}
		}
		k := libraryKey([]any{plugin, media})
		progress := map[string]any{
			"pluginId": plugin, "mediaId": media, "episodeId": episode,
			"positionSec": pm["positionSec"], "at": nowMS(),
		}
		if playlist != nil {
			progress["playlistId"] = playlist
		}
		if dur, ok := pm["durationSec"]; ok {
			progress["durationSec"] = dur
		}
		pk, err := progressKey(p)
		if err != nil {
			return nil, err
		}
		completedFlag, err := libFlag(p, "completed")
		if err != nil {
			return nil, err
		}
		completed := (completedFlag != nil && *completedFlag)
		if old, ok := data.Progress[pk].(map[string]any); ok && old["completed"] == true {
			completed = true
		}
		if completed {
			progress["completed"] = true
		}
		entry, ok := data.Entries[k].(map[string]any)
		if !ok {
			return nil, Invalid("请先保存片库条目")
		}
		entry["lastProgress"] = cloneJSON(progress)
		entry["updatedAt"] = nowMS()
		data.Progress[pk] = cloneJSON(progress)
		out = progress
	case "progress.get":
		pk, err := progressKey(p)
		if err != nil {
			return nil, err
		}
		if v, ok := data.Progress[pk]; ok {
			return v, nil
		}
		return nil, nil
	case "history.clear":
		data.Progress = map[string]any{}
		for _, e := range data.Entries {
			if em, ok := e.(map[string]any); ok {
				delete(em, "lastProgress")
			}
		}
		out = nil
	case "history.remove":
		items, ok := toSlice(pm["items"])
		if !ok {
			return nil, Invalid("items 必须为作品数组")
		}
		if len(items) == 0 || len(items) > 500 {
			return nil, Invalid("一次选择 1–500 部作品")
		}
		selected := map[string]bool{}
		for _, item := range items {
			plugin, err := libIdent(item, "pluginId")
			if err != nil {
				return nil, err
			}
			media, err := libIdent(item, "mediaId")
			if err != nil {
				return nil, err
			}
			selected[libraryKey([]any{plugin, media})] = true
		}
		for pk, pv := range data.Progress {
			progress := toMap(pv)
			plugin, _ := progress["pluginId"].(string)
			media, _ := progress["mediaId"].(string)
			if selected[libraryKey([]any{plugin, media})] {
				delete(data.Progress, pk)
			}
		}
		for k := range selected {
			if em, ok := data.Entries[k].(map[string]any); ok {
				delete(em, "lastProgress")
			}
		}
		out = nil
	default:
		return nil, NewError("UNSUPPORTED", "未知片库操作")
	}
	if action != "list" && action != "get" && action != "progress.get" && action != "sources.get" {
		raw, _ := json.Marshal(data)
		if err := atomicWrite(l.path, raw); err != nil {
			return nil, err
		}
		l.data = data
	}
	return out, nil
}

var _ = strings.TrimSpace

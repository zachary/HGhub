package hpp

import (
	"fmt"
	"slices"
	"strings"
)

func contentSupports(m string) bool {
	return slices.Contains([]string{
		"home.getSections", "live.getGroups", "live.listChannels", "live.getProgrammes",
		"articles.list", "articles.getDetail", "catalog.getCategories", "catalog.getFilters",
		"search.getFilters", "library.listMedia", "library.listFolders", "library.listFollowing",
		"progress.report", "updates.check", "comments.list", "comments.send", "comments.like",
		"interact.like", "interact.favorite", "interact.follow",
	}, m)
}

func contentCount(o map[string]any, k string) error {
	if v, ok := o[k]; ok {
		if !isNonNegativeInt(v) {
			return Internal(k + ": 必须为非负整数")
		}
	}
	return nil
}

func contentBoolean(o map[string]any, k string) error {
	if v, ok := o[k]; ok {
		if _, ok := v.(bool); !ok {
			return Internal(k + ": 必须为布尔值")
		}
	}
	return nil
}

func validateInteraction(v any) (any, error) {
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"liked", "favorited"} {
		if err := contentBoolean(o, key); err != nil {
			return nil, err
		}
	}
	if v, ok := o["likedEpisodeIds"]; ok {
		ids, ok := toSlice(v)
		if !ok {
			return nil, Internal("likedEpisodeIds: 必须为数组")
		}
		for _, item := range ids {
			s, ok := item.(string)
			if !ok || s == "" || len(s) > 256 {
				return nil, Internal("likedEpisodeIds: 标识必须为 1–256 字节")
			}
		}
	}
	keepKeys(o, "liked", "favorited", "likedEpisodeIds")
	return o, nil
}

func contentRows(v any, max int, path string, warnings *[]string, parse func(any, *[]string) (any, error)) (any, error) {
	a, ok := toSlice(v)
	if !ok {
		return nil, Internal(path + ": 必须为数组")
	}
	if len(a) > max {
		*warnings = append(*warnings, fmt.Sprintf("%s: 超量条目已丢弃", path))
	}
	out := make([]any, 0, min(len(a), max))
	ids := map[string]bool{}
	for i, item := range a {
		if i >= max {
			break
		}
		parsed, err := parse(item, warnings)
		if err != nil {
			*warnings = append(*warnings, fmt.Sprintf("%s[%d]: %s", path, i, AsPluginError(err).Message))
			continue
		}
		m := toMap(parsed)
		if m != nil {
			if _, hasID := m["id"]; hasID {
				raw := fmt.Sprintf("%v", m["id"])
				if ids[raw] {
					*warnings = append(*warnings, fmt.Sprintf("%s[%d].id: 重复条目已丢弃", path, i))
					continue
				}
				ids[raw] = true
			}
		}
		out = append(out, parsed)
	}
	return out, nil
}

func contentPage(v any, path string, warnings *[]string, parse func(any, *[]string) (any, error)) (any, error) {
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	itemsRaw := o["items"]
	delete(o, "items")
	items, err := contentRows(itemsRaw, 100, path, warnings, parse)
	if err != nil {
		return nil, err
	}
	keepKeys(o, "next", "total")
	if n, ok := o["next"]; ok && n != nil {
		if _, ok := n.(string); !ok {
			return nil, Internal(path + ".next: 必须为字符串或 null")
		}
	}
	if err := contentCount(o, "total"); err != nil {
		return nil, err
	}
	o["items"] = items
	return o, nil
}

func contentOption(v any) (any, error) {
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	if err := requireID(o, "id"); err != nil {
		return nil, err
	}
	if _, err := requiredStr(o, "label"); err != nil {
		return nil, err
	}
	_ = clampText(o, "label", 200)
	keepKeys(o, "id", "label")
	return o, nil
}

func contentFilters(v any, w *[]string) (any, error) {
	return contentRows(v, 100, "filters", w, func(item any, w *[]string) (any, error) {
		o, err := objectOf(item)
		if err != nil {
			return nil, err
		}
		if err := requireID(o, "id"); err != nil {
			return nil, err
		}
		if _, err := requiredStr(o, "label"); err != nil {
			return nil, err
		}
		_ = clampText(o, "label", 200)
		if err := contentBoolean(o, "multiple"); err != nil {
			return nil, err
		}
		optsRaw := o["options"]
		delete(o, "options")
		opts, err := contentRows(optsRaw, 100, "options", w, func(v any, _ *[]string) (any, error) { return contentOption(v) })
		if err != nil {
			return nil, err
		}
		keepKeys(o, "id", "label", "multiple")
		o["options"] = opts
		return o, nil
	})
}

func contentCategory(v any, depth int, w *[]string) (any, error) {
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	if err := requireID(o, "id"); err != nil {
		return nil, err
	}
	if _, err := requiredStr(o, "label"); err != nil {
		return nil, err
	}
	_ = clampText(o, "label", 200)
	if childrenRaw, ok := o["children"]; ok {
		delete(o, "children")
		if depth >= 2 {
			return nil, Internal("分类至多两层")
		}
		children, err := contentRows(childrenRaw, 100, "children", w, func(v any, w *[]string) (any, error) {
			return contentCategory(v, depth+1, w)
		})
		if err != nil {
			return nil, err
		}
		o["children"] = children
	}
	if filtersRaw, ok := o["filters"]; ok {
		delete(o, "filters")
		filters, err := contentFilters(filtersRaw, w)
		if err != nil {
			return nil, err
		}
		o["filters"] = filters
	}
	if sortsRaw, ok := o["sorts"]; ok {
		delete(o, "sorts")
		sorts, err := contentRows(sortsRaw, 100, "sorts", w, func(v any, _ *[]string) (any, error) { return contentOption(v) })
		if err != nil {
			return nil, err
		}
		o["sorts"] = sorts
	}
	keepKeys(o, "id", "label", "children", "filters", "sorts")
	return o, nil
}

func contentAuthor(v any, http bool) (any, error) {
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	if err := requireID(o, "id"); err != nil {
		return nil, err
	}
	if _, err := requiredStr(o, "name"); err != nil {
		return nil, err
	}
	_ = clampText(o, "name", 200)
	_ = clampText(o, "description", 5000)
	if err := contentCount(o, "followers"); err != nil {
		return nil, err
	}
	if avatar, ok := o["avatar"]; ok {
		res, err := validateResource(avatar, http)
		if err != nil {
			return nil, err
		}
		o["avatar"] = res
	}
	keepKeys(o, "id", "name", "avatar", "description", "followers")
	return o, nil
}

func contentComment(v any, http bool, depth int, w *[]string) (any, error) {
	if depth > 30 {
		return nil, Internal("回复嵌套过深")
	}
	o, err := objectOf(v)
	if err != nil {
		return nil, err
	}
	if err := requireID(o, "id"); err != nil {
		return nil, err
	}
	if _, err := requiredStr(o, "text"); err != nil {
		return nil, err
	}
	_ = clampText(o, "text", 5000)
	authorRaw := o["author"]
	delete(o, "author")
	a, err := objectOf(authorRaw)
	if err != nil {
		return nil, err
	}
	if _, err := requiredStr(a, "name"); err != nil {
		return nil, err
	}
	_ = clampText(a, "name", 200)
	if _, ok := a["id"]; ok {
		if err := requireID(a, "id"); err != nil {
			return nil, err
		}
	}
	if avatar, ok := a["avatar"]; ok {
		res, err := validateResource(avatar, http)
		if err != nil {
			return nil, err
		}
		a["avatar"] = res
	}
	keepKeys(a, "id", "name", "avatar")
	o["author"] = a
	for _, k := range []string{"createdAt", "likes", "replyCount"} {
		if err := contentCount(o, k); err != nil {
			return nil, err
		}
	}
	for _, k := range []string{"liked", "pinned"} {
		if err := contentBoolean(o, k); err != nil {
			return nil, err
		}
	}
	_ = clampText(o, "region", 200)
	if repliesRaw, ok := o["replies"]; ok {
		delete(o, "replies")
		replies, err := contentRows(repliesRaw, 100, "replies", w, func(v any, w *[]string) (any, error) {
			return contentComment(v, http, depth+1, w)
		})
		if err != nil {
			return nil, err
		}
		o["replies"] = replies
	}
	keepKeys(o, "id", "author", "text", "createdAt", "likes", "liked", "replyCount", "replies", "pinned", "region")
	return o, nil
}

func contentArticle(v any, http, detail bool, w *[]string) (any, error) {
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
	_ = clampText(o, "title", 200)
	_ = clampText(o, "summary", 5000)
	if err := contentCount(o, "publishedAt"); err != nil {
		return nil, err
	}
	if _, ok := o["mediaId"]; ok {
		if err := requireID(o, "mediaId"); err != nil {
			return nil, err
		}
	}
	if cover, ok := o["cover"]; ok {
		res, err := validateResource(cover, http)
		if err != nil {
			return nil, err
		}
		o["cover"] = res
	}
	if author, ok := o["author"]; ok {
		res, err := contentAuthor(author, http)
		if err != nil {
			return nil, err
		}
		o["author"] = res
	}
	if tagsRaw, ok := o["tags"]; ok {
		tags, err := contentRows(tagsRaw, 20, "tags", w, func(v any, _ *[]string) (any, error) {
			s, ok := v.(string)
			if !ok {
				return nil, Internal("tag 必须为文本")
			}
			return takeRunes(s, 30), nil
		})
		if err != nil {
			return nil, err
		}
		o["tags"] = tags
	}
	if statsRaw, ok := o["stats"]; ok {
		s := toMap(statsRaw)
		if s == nil {
			return nil, Internal("stats 必须为对象")
		}
		keepKeys(s, "likes", "comments", "favorites", "hot")
		for _, key := range []string{"likes", "comments", "favorites", "hot"} {
			if err := contentCount(s, key); err != nil {
				return nil, err
			}
		}
		o["stats"] = s
	}
	if detail {
		for _, key := range []string{"contentHtml", "contentText"} {
			if val, ok := o[key]; ok {
				s, ok := val.(string)
				if !ok {
					return nil, Internal(key + " 必须为文本")
				}
				if len(s) > 512*1024 {
					end := 512 * 1024
					for end > 0 && s[end]&0xc0 == 0x80 {
						end--
					}
					o[key] = s[:end]
					*w = append(*w, fmt.Sprintf("%s: 正文已截断", key))
				}
			}
		}
		if streamsRaw, ok := o["streams"]; ok {
			delete(o, "streams")
			if arr, ok := toSlice(streamsRaw); ok && len(arr) == 0 {
				o["streams"] = streamsRaw
			} else {
				playback, err := validatePlayback(map[string]any{"streams": streamsRaw}, http, false)
				if err != nil {
					return nil, err
				}
				o["streams"] = playback.(map[string]any)["streams"]
			}
		}
		if interRaw, ok := o["interaction"]; ok {
			delete(o, "interaction")
			inter, err := validateInteraction(interRaw)
			if err != nil {
				return nil, err
			}
			state := inter.(map[string]any)
			keepKeys(state, "liked", "favorited")
			o["interaction"] = state
		}
		keepKeys(o, "id", "title", "summary", "cover", "tags", "author", "stats", "publishedAt",
			"mediaId", "contentHtml", "contentText", "streams", "interaction")
	} else {
		keepKeys(o, "id", "title", "summary", "cover", "tags", "author", "stats", "publishedAt", "mediaId")
	}
	return o, nil
}

func validateContentResult(m string, v any, http bool, w *[]string) (any, error) {
	switch m {
	case "live.getGroups":
		return contentRows(v, 100, m, w, func(v any, _ *[]string) (any, error) { return contentOption(v) })
	case "live.listChannels":
		return contentPage(v, m, w, func(v any, _ *[]string) (any, error) {
			o, err := objectOf(v)
			if err != nil {
				return nil, err
			}
			if err := requireID(o, "id"); err != nil {
				return nil, err
			}
			if _, err := requiredStr(o, "name"); err != nil {
				return nil, err
			}
			_ = clampText(o, "name", 200)
			_ = clampText(o, "now", 5000)
			if err := contentCount(o, "number"); err != nil {
				return nil, err
			}
			if _, ok := o["groupId"]; ok {
				if err := requireID(o, "groupId"); err != nil {
					return nil, err
				}
			}
			if logo, ok := o["logo"]; ok {
				res, err := validateResource(logo, http)
				if err != nil {
					return nil, err
				}
				o["logo"] = res
			}
			keepKeys(o, "id", "name", "logo", "number", "groupId", "now")
			return o, nil
		})
	case "live.getProgrammes":
		return contentRows(v, 100, m, w, func(v any, _ *[]string) (any, error) {
			o, err := objectOf(v)
			if err != nil {
				return nil, err
			}
			if _, err := requiredStr(o, "title"); err != nil {
				return nil, err
			}
			_ = clampText(o, "title", 200)
			_ = clampText(o, "description", 5000)
			for _, key := range []string{"startAt", "endAt"} {
				if _, ok := o[key]; !ok {
					return nil, Internal("节目单缺少时间")
				}
				if err := contentCount(o, key); err != nil {
					return nil, err
				}
			}
			if asFloat(o["endAt"]) <= asFloat(o["startAt"]) {
				return nil, Internal("节目结束必须晚于开始")
			}
			keepKeys(o, "title", "description", "startAt", "endAt")
			return o, nil
		})
	case "articles.list":
		return contentPage(v, m, w, func(v any, w *[]string) (any, error) { return contentArticle(v, http, false, w) })
	case "articles.getDetail":
		return contentArticle(v, http, true, w)
	case "home.getSections":
		return contentPage(v, m, w, func(v any, w *[]string) (any, error) {
			o, err := objectOf(v)
			if err != nil {
				return nil, err
			}
			if err := requireID(o, "id"); err != nil {
				return nil, err
			}
			layout, _ := o["layout"].(string)
			if !slices.Contains([]string{"banner", "row", "grid", "list"}, layout) {
				return nil, Internal("layout 无效")
			}
			if v, ok := o["imageAspect"]; ok {
				s, _ := v.(string)
				if !slices.Contains([]string{"portrait", "landscape"}, s) {
					return nil, Internal("imageAspect 无效")
				}
			}
			if err := contentBoolean(o, "more"); err != nil {
				return nil, err
			}
			_ = clampText(o, "title", 200)
			itemsRaw := o["items"]
			delete(o, "items")
			items, err := contentRows(itemsRaw, 100, "items", w, func(v any, _ *[]string) (any, error) {
				return validateMediaItem(v, http)
			})
			if err != nil {
				return nil, err
			}
			keepKeys(o, "id", "title", "layout", "imageAspect", "more")
			o["items"] = items
			return o, nil
		})
	case "catalog.getCategories":
		return contentRows(v, 100, m, w, func(v any, w *[]string) (any, error) {
			return contentCategory(v, 1, w)
		})
	case "catalog.getFilters":
		o, err := objectOf(v)
		if err != nil {
			return nil, err
		}
		keepKeys(o, "filters", "sorts")
		if filtersRaw, ok := o["filters"]; ok {
			delete(o, "filters")
			filters, err := contentFilters(filtersRaw, w)
			if err != nil {
				return nil, err
			}
			o["filters"] = filters
		}
		if sortsRaw, ok := o["sorts"]; ok {
			delete(o, "sorts")
			sorts, err := contentRows(sortsRaw, 100, "sorts", w, func(v any, _ *[]string) (any, error) { return contentOption(v) })
			if err != nil {
				return nil, err
			}
			o["sorts"] = sorts
		}
		return o, nil
	case "search.getFilters":
		return contentFilters(v, w)
	case "library.listMedia":
		return contentPage(v, m, w, func(v any, _ *[]string) (any, error) { return validateMediaItem(v, http) })
	case "library.listFollowing":
		return contentPage(v, m, w, func(v any, _ *[]string) (any, error) { return contentAuthor(v, http) })
	case "library.listFolders":
		return contentRows(v, 100, m, w, func(v any, _ *[]string) (any, error) {
			o, err := objectOf(v)
			if err != nil {
				return nil, err
			}
			if err := requireID(o, "id"); err != nil {
				return nil, err
			}
			if _, err := requiredStr(o, "label"); err != nil {
				return nil, err
			}
			_ = clampText(o, "label", 200)
			if err := contentCount(o, "count"); err != nil {
				return nil, err
			}
			keepKeys(o, "id", "label", "count")
			return o, nil
		})
	case "updates.check":
		return contentRows(v, 50, m, w, func(v any, _ *[]string) (any, error) {
			o, err := objectOf(v)
			if err != nil {
				return nil, err
			}
			if err := requireID(o, "mediaId"); err != nil {
				return nil, err
			}
			for _, k := range []string{"episodeCount", "updatedAt"} {
				if err := contentCount(o, k); err != nil {
					return nil, err
				}
			}
			_ = clampText(o, "latestLabel", 200)
			keepKeys(o, "mediaId", "episodeCount", "updatedAt", "latestLabel")
			return o, nil
		})
	case "comments.list":
		return contentPage(v, m, w, func(v any, w *[]string) (any, error) { return contentComment(v, http, 0, w) })
	case "comments.send":
		if v != nil {
			return contentComment(v, http, 0, w)
		}
		return nil, nil
	case "comments.like", "interact.like", "interact.favorite", "interact.follow", "progress.report":
		if v == nil {
			return nil, nil
		}
		return nil, Internal(m + ": 必须无返回值")
	default:
		return nil, Internal(m + ": 必须无返回值")
	}
}

var _ = strings.TrimSpace

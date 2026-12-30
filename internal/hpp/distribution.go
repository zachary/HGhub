package hpp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const jsLimit = 2 * 1024 * 1024
const manifestLimit = 1024 * 1024

type ImportItem struct {
	Key              string       `json:"key"`
	ID               string       `json:"id"`
	Name             string       `json:"name"`
	Description      string       `json:"description"`
	Version          string       `json:"version"`
	Source           string       `json:"source"`
	InstalledVersion *string      `json:"installedVersion"`
	Error            *PluginError `json:"error"`
}

type SubscriptionPreview struct {
	Location    string `json:"location"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type ImportPreview struct {
	Token         string                `json:"token"`
	Name          string                `json:"name"`
	Description   string                `json:"description"`
	Items         []ImportItem          `json:"items"`
	UpdatesOnly   bool                  `json:"updatesOnly"`
	Subscriptions []SubscriptionPreview `json:"subscriptions"`
}

type ImportOutcome struct {
	Key    string       `json:"key"`
	ID     string       `json:"id"`
	Plugin *PluginInfo  `json:"plugin"`
	Error  *PluginError `json:"error"`
}

type ImportReport struct {
	Items []ImportOutcome `json:"items"`
}

type UpdateStatus struct {
	ID     string       `json:"id"`
	Status string       `json:"status"`
	Error  *PluginError `json:"error"`
}

type UpdateCheck struct {
	Preview  ImportPreview  `json:"preview"`
	Statuses []UpdateStatus `json:"statuses"`
}

type Candidate struct {
	Info     ImportItem   `json:"info"`
	Origin   PluginOrigin `json:"origin"`
	Code     *string      `json:"code"`
	Expected *[2]string   `json:"expected"`
	Revision *string      `json:"revision"`
}

type stagedPending struct {
	Created       time.Time
	Items         []Candidate
	UpdatesOnly   bool
	Subscriptions []SubscriptionPreview
}

type distOp struct {
	ctx           context.Context
	cancelFn      context.CancelFunc
	cancelledFlag atomic.Bool
}

func (o *distOp) cancelled() bool {
	return o == nil || o.cancelledFlag.Load() || o.ctx.Err() != nil
}

type distributionState struct {
	mu      sync.Mutex
	pending map[string]*stagedPending
	active  map[string]*distOp
}

func (d *distributionState) init() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending == nil {
		d.pending = map[string]*stagedPending{}
	}
	if d.active == nil {
		d.active = map[string]*distOp{}
	}
}

type distOperation struct {
	state *distributionState
	id    string
	op    *distOp
}

func (o *distOperation) cancelled() bool { return o.op.cancelled() }
func (o *distOperation) done() {
	o.op.cancelFn()
	o.op.cancelledFlag.Store(true)
	o.state.mu.Lock()
	delete(o.state.active, o.id)
	o.state.mu.Unlock()
}

func (d *distributionState) begin(id string) (*distOperation, error) {
	if id == "" || len(id) > 128 {
		return nil, Invalid("requestId 无效")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.active[id]; exists {
		return nil, Invalid("requestId 已在使用")
	}
	ctx, cancel := context.WithCancel(context.Background())
	op := &distOp{ctx: ctx, cancelFn: cancel}
	d.active[id] = op
	return &distOperation{state: d, id: id, op: op}, nil
}

func (d *distributionState) cancel(id string) {
	d.mu.Lock()
	op, ok := d.active[id]
	d.mu.Unlock()
	if ok {
		op.cancelledFlag.Store(true)
		op.cancelFn()
	}
}

func (d *distributionState) stage(name, description string, items []Candidate, updatesOnly bool, subscriptions []SubscriptionPreview) ImportPreview {
	token := newUUID()
	now := time.Now()
	infos := make([]ImportItem, 0, len(items))
	newBytes := 0
	for _, c := range items {
		infos = append(infos, c.Info)
		if c.Code != nil {
			newBytes += len(*c.Code)
		}
	}
	if subscriptions == nil {
		subscriptions = []SubscriptionPreview{}
	}
	preview := ImportPreview{
		Token: token, Name: name, Description: description, Items: infos,
		UpdatesOnly: updatesOnly, Subscriptions: subscriptions,
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, pending := range d.pending {
		if now.Sub(pending.Created) >= 900*time.Second {
			delete(d.pending, key)
		}
	}
	stagedBytes := 0
	for _, pending := range d.pending {
		for _, c := range pending.Items {
			if c.Code != nil {
				stagedBytes += len(*c.Code)
			}
		}
	}
	for len(d.pending) >= 16 || stagedBytes+newBytes > 32*jsLimit {
		var oldestKey string
		var oldest time.Time
		for key, pending := range d.pending {
			if oldestKey == "" || pending.Created.Before(oldest) {
				oldestKey = key
				oldest = pending.Created
			}
		}
		if oldestKey == "" {
			break
		}
		removed := d.pending[oldestKey]
		for _, c := range removed.Items {
			if c.Code != nil {
				stagedBytes -= len(*c.Code)
			}
		}
		delete(d.pending, oldestKey)
	}
	d.pending[token] = &stagedPending{
		Created: now, Items: items, UpdatesOnly: updatesOnly, Subscriptions: subscriptions,
	}
	return preview
}

type document struct {
	text          string
	finalLocation string
}

func isRemoteLocation(location string) bool {
	lower := strings.ToLower(location)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func decodeUTF8(bytes []byte) (string, error) {
	if !utf8Valid(bytes) {
		return "", Invalid("插件文件必须为 UTF-8")
	}
	return strings.TrimPrefix(string(bytes), "\ufeff"), nil
}

func utf8Valid(b []byte) bool {
	return json.Valid([]byte(`"` + strings.ReplaceAll(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(string(b)), "\n", `\n`) + `"`))
}

func parseManifest(text string) (map[string]any, bool, error) {
	var parsed any
	err := json.Unmarshal([]byte(text), &parsed)
	if err == nil {
		m, ok := parsed.(map[string]any)
		if !ok {
			return nil, false, Invalid("JSON 文件必须包含 plugins 数组")
		}
		entries, ok := m["plugins"].([]any)
		if !ok {
			return nil, false, Invalid("JSON 文件必须包含 plugins 数组")
		}
		if len(text) > manifestLimit || len(entries) > 500 {
			return nil, false, Invalid("插件列表超过 1 MiB 或 500 个条目")
		}
		return m, true, nil
	}
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
		return nil, false, Invalid("插件列表 JSON 无效：" + err.Error())
	}
	return nil, false, nil
}

func resolveManifestEntry(base, reference string) (string, error) {
	if isRemoteLocation(base) {
		baseURL, err := url.Parse(base)
		if err != nil {
			return "", Invalid("列表条目地址无效")
		}
		refURL, err := url.Parse(reference)
		if err != nil {
			return "", Invalid("列表条目地址无效")
		}
		resolved := baseURL.ResolveReference(refURL)
		if resolved.Scheme != "http" && resolved.Scheme != "https" {
			return "", Invalid("远程列表只能引用 HTTP(S) 插件")
		}
		return resolved.String(), nil
	}
	if isRemoteLocation(reference) {
		return reference, nil
	}
	if strings.HasPrefix(base, "content://") {
		return "", NewError("UNSUPPORTED", "请先选择列表所在目录并授权，或分别选择插件文件")
	}
	if filepath.IsAbs(reference) {
		return reference, nil
	}
	return filepath.Join(filepath.Dir(base), reference), nil
}

func (m *PluginManager) distributionNetwork() (*Network, error) {
	meta, err := ParseMeta(map[string]any{
		"id": "host.distribution", "name": "插件分发", "version": "0.0.1", "protocol": 1, "allowInsecureHttp": true,
	})
	if err != nil {
		return nil, err
	}
	return NewNetwork(meta, filepath.Join(m.root, ".distribution"), m.strict, m.cooldown)
}

func (m *PluginManager) loadDocument(location string, ctx context.Context) (document, error) {
	if err := ctx.Err(); err != nil {
		return document{}, Cancelled()
	}
	if isRemoteLocation(location) {
		network, err := m.distributionNetwork()
		if err != nil {
			return document{}, err
		}
		params := FromJSON(map[string]any{
			"url": location, "responseType": "bytes", "credentials": "omit", "maxBytes": jsLimit, "retry": 0,
		})
		response, err := network.Fetch(ctx, params)
		if err != nil {
			return document{}, err
		}
		meta := toMap(response.JSON())
		if meta["ok"] != true {
			status := int(asFloat(meta["status"]))
			return document{}, NewError("NETWORK", "下载失败：HTTP "+itoa(status))
		}
		field, ok := response.Field("data")
		if !ok {
			return document{}, Internal("下载缺少内容")
		}
		raw, err := field.Bytes()
		if err != nil {
			return document{}, err
		}
		text, err := decodeUTF8(raw)
		if err != nil {
			return document{}, err
		}
		finalLocation, _ := meta["url"].(string)
		if finalLocation == "" {
			finalLocation = location
		}
		return document{text: text, finalLocation: finalLocation}, nil
	}
	if strings.HasPrefix(location, "content://") {
		return document{}, NewError("UNSUPPORTED", "当前宿主不支持文件提供者地址")
	}
	abs, err := filepath.Abs(location)
	if err != nil {
		return document{}, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return document{}, err
	}
	file, err := os.Open(real)
	if err != nil {
		return document{}, err
	}
	defer file.Close()
	raw := make([]byte, 0, 4096)
	buf := make([]byte, 4096)
	for len(raw) <= jsLimit {
		n, err := file.Read(buf)
		if n > 0 {
			raw = append(raw, buf[:n]...)
			if len(raw) > jsLimit {
				return document{}, Invalid("插件文件超过 2 MiB")
			}
		}
		if err != nil {
			break
		}
	}
	text, err := decodeUTF8(raw)
	if err != nil {
		return document{}, err
	}
	return document{text: text, finalLocation: real}, nil
}

func itoa(n int) string {
	return strings.TrimSpace(jsonNumber(n))
}

func jsonNumber(n int) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

func (m *PluginManager) installedVersion(id string) *string {
	m.pluginsMu.RLock()
	p, ok := m.plugins[id]
	m.pluginsMu.RUnlock()
	if !ok {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.entry.Meta.Version
	return &v
}

func (m *PluginManager) candidatesFor(location string, doc document, op *distOperation) (string, string, []Candidate, error) {
	if list, isManifest, err := parseManifest(doc.text); err != nil {
		return "", "", nil, err
	} else if isManifest {
		entries, _ := list["plugins"].([]any)
		items := make([]Candidate, 0, len(entries))
		for _, entryRaw := range entries {
			if op.cancelled() {
				return "", "", nil, Cancelled()
			}
			entry := toMap(entryRaw)
			if entry == nil {
				continue
			}
			id, _ := entry["id"].(string)
			name, _ := entry["name"].(string)
			version, _ := entry["version"].(string)
			reference, _ := entry["url"].(string)
			resolved, resolveErr := func() (string, error) {
				identity := map[string]any{"id": id, "name": name, "version": version, "protocol": 1}
				if _, err := ParseMeta(identity); err != nil {
					return "", err
				}
				if reference == "" {
					return "", Invalid("列表条目缺少 url")
				}
				return resolveManifestEntry(doc.finalLocation, reference)
			}()
			source := ""
			var itemErr *PluginError
			if resolveErr != nil {
				itemErr = AsPluginError(resolveErr)
			} else {
				source = resolved
			}
			manifestLoc := location
			var manifestName *string
			if n, ok := list["name"].(string); ok {
				manifestName = &n
			}
			description, _ := entry["description"].(string)
			items = append(items, Candidate{
				Info: ImportItem{
					Key: newUUID(), ID: id, Name: name, Description: description, Version: version,
					Source: source, InstalledVersion: m.installedVersion(id), Error: itemErr,
				},
				Origin:   PluginOrigin{Kind: "manifest", Location: source, Manifest: &manifestLoc, ManifestName: manifestName},
				Expected: &[2]string{id, version},
			})
		}
		name, _ := list["name"].(string)
		if name == "" {
			name = "插件列表"
		}
		description, _ := list["description"].(string)
		return name, description, items, nil
	}
	meta, err := InspectSource(doc.text)
	if err != nil {
		return "", "", nil, err
	}
	kind := "file"
	if isRemoteLocation(location) {
		kind = "url"
	}
	code := doc.text
	return meta.Name, meta.Description, []Candidate{{
		Info: ImportItem{
			Key: newUUID(), ID: meta.ID, Name: meta.Name, Description: meta.Description,
			Version: meta.Version, Source: location, InstalledVersion: m.installedVersion(meta.ID),
		},
		Origin: PluginOrigin{Kind: kind, Location: location},
		Code:   &code, Expected: &[2]string{meta.ID, meta.Version},
	}}, nil
}

func (m *PluginManager) PreviewImport(locations []string, requestID string) (ImportPreview, error) {
	if len(locations) == 0 || len(locations) > 500 {
		return ImportPreview{}, Invalid("一次选择 1 至 500 个文件或地址")
	}
	op, err := m.distribution.begin(requestID)
	if err != nil {
		return ImportPreview{}, err
	}
	defer op.done()
	name := "导入插件"
	description := ""
	var items []Candidate
	var subscriptions []SubscriptionPreview
	single := len(locations) == 1
	for _, location := range locations {
		doc, err := m.loadDocument(location, op.op.ctx)
		if err == nil {
			finalLocation := location
			if !isRemoteLocation(location) {
				finalLocation = doc.finalLocation
			}
			_, isManifest, manifestErr := parseManifest(doc.text)
			subscribe := err == nil && isRemoteLocation(finalLocation) && manifestErr == nil && isManifest
			itemName, itemDesc, candidates, err2 := m.candidatesFor(finalLocation, doc, op)
			if err2 != nil {
				err = err2
			} else {
				if subscribe {
					subscriptions = append(subscriptions, SubscriptionPreview{
						Location: finalLocation, Name: itemName, Description: itemDesc,
					})
				}
				if single {
					name = itemName
					description = itemDesc
				}
				bytes := 0
				for _, c := range items {
					if c.Code != nil {
						bytes += len(*c.Code)
					}
				}
				for i := range candidates {
					if candidates[i].Code != nil {
						size := len(*candidates[i].Code)
						if bytes+size > 32*jsLimit {
							candidates[i].Code = nil
						} else {
							bytes += size
						}
					}
				}
				items = append(items, candidates...)
				err = nil
			}
		}
		if err != nil {
			pe := AsPluginError(err)
			if pe.Code == "CANCELLED" {
				return ImportPreview{}, pe
			}
			items = append(items, Candidate{
				Info: ImportItem{
					Key: newUUID(), Name: location, Source: location, Error: pe,
				},
				Origin: PluginOrigin{Kind: "file", Location: location},
			})
		}
		if len(items) > 500 {
			return ImportPreview{}, Invalid("本次导入超过 500 个条目")
		}
	}
	if op.cancelled() {
		return ImportPreview{}, Cancelled()
	}
	return m.distribution.stage(name, description, items, false, subscriptions), nil
}

func (m *PluginManager) DiscardImport(token string) {
	m.distribution.mu.Lock()
	delete(m.distribution.pending, token)
	m.distribution.mu.Unlock()
}

func (m *PluginManager) ApplyImport(token string, selected []string, allowDowngrade, installOnly bool, requestID string) (ImportReport, error) {
	op, err := m.distribution.begin(requestID)
	if err != nil {
		return ImportReport{}, err
	}
	defer op.done()
	m.distribution.mu.Lock()
	pending, ok := m.distribution.pending[token]
	if !ok || time.Since(pending.Created) >= 900*time.Second {
		m.distribution.mu.Unlock()
		return ImportReport{}, Invalid("导入预览已过期，请重新读取")
	}
	if len(selected) == 0 {
		m.distribution.mu.Unlock()
		return ImportReport{}, Invalid("请选择有效的插件条目")
	}
	for _, key := range selected {
		found := false
		for _, c := range pending.Items {
			if c.Info.Key == key {
				found = true
				break
			}
		}
		if !found {
			m.distribution.mu.Unlock()
			return ImportReport{}, Invalid("请选择有效的插件条目")
		}
	}
	delete(m.distribution.pending, token)
	m.distribution.mu.Unlock()
	outcomes := []ImportOutcome{}
	for _, candidate := range pending.Items {
		if !containsString(selected, candidate.Info.Key) {
			continue
		}
		plugin, err := func() (*PluginInfo, error) {
			if op.cancelled() {
				return nil, Cancelled()
			}
			if candidate.Info.Error != nil {
				return nil, candidate.Info.Error
			}
			code := ""
			if candidate.Code != nil {
				code = *candidate.Code
			} else {
				doc, err := m.loadDocument(candidate.Origin.Location, op.op.ctx)
				if err != nil {
					return nil, err
				}
				code = doc.text
			}
			meta, err := InspectSource(code)
			if err != nil {
				return nil, err
			}
			if candidate.Expected != nil && (candidate.Expected[0] != meta.ID || candidate.Expected[1] != meta.Version) {
				return nil, Invalid("文件的 id 或 version 与列表不一致")
			}
			if op.cancelled() {
				return nil, Cancelled()
			}
			source := candidate.Origin.Location
			if candidate.Origin.Manifest != nil {
				source = *candidate.Origin.Manifest
			}
			var enabled *bool
			if !pending.UpdatesOnly {
				v := !installOnly
				enabled = &v
			}
			downgrade := !pending.UpdatesOnly && allowDowngrade
			return m.installCode(code, &source, &candidate.Origin, downgrade, enabled, candidate.Revision, false)
		}()
		var outcomeErr *PluginError
		if err != nil {
			outcomeErr = AsPluginError(err)
		}
		outcomes = append(outcomes, ImportOutcome{
			Key: candidate.Info.Key, ID: candidate.Info.ID, Plugin: plugin, Error: outcomeErr,
		})
	}
	m.DiscardImport(token)
	return ImportReport{Items: outcomes}, nil
}

func (m *PluginManager) updateOrigin(entry IndexEntry) *PluginOrigin {
	if entry.Meta.UpdateURL != nil {
		return &PluginOrigin{Kind: "url", Location: *entry.Meta.UpdateURL}
	}
	if entry.Origin != nil {
		target := entry.Origin.Location
		if entry.Origin.Manifest != nil {
			target = *entry.Origin.Manifest
		}
		if isRemoteLocation(target) {
			originCopy := *entry.Origin
			return &originCopy
		}
	}
	if entry.Source != nil && isRemoteLocation(*entry.Source) {
		return &PluginOrigin{Kind: "url", Location: *entry.Source}
	}
	return nil
}

func (m *PluginManager) updateCandidate(id string, op *distOperation) (*Candidate, error) {
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	entry := p.entry
	revision := p.revision
	p.mu.Unlock()
	origin := m.updateOrigin(entry)
	if origin == nil {
		return nil, NewError("UNSUPPORTED", "没有更新地址")
	}
	nextOrigin := *origin
	var code string
	if origin.Kind == "manifest" {
		if origin.Manifest == nil {
			return nil, Invalid("缺少来源列表")
		}
		doc, err := m.loadDocument(*origin.Manifest, op.op.ctx)
		if err != nil {
			return nil, err
		}
		if _, isManifest, err := parseManifest(doc.text); err != nil {
			return nil, err
		} else if !isManifest {
			return nil, Invalid("来源列表已不再是 JSON 插件列表")
		}
		_, _, candidates, err := m.candidatesFor(*origin.Manifest, doc, op)
		if err != nil {
			return nil, err
		}
		var matches []Candidate
		for _, c := range candidates {
			if c.Info.ID == id {
				matches = append(matches, c)
			}
		}
		if len(matches) == 0 {
			return nil, NewError("NOT_FOUND", "来源列表已不包含该插件")
		}
		if len(matches) > 1 {
			return nil, Invalid("来源列表包含重复插件 ID")
		}
		candidate := matches[0]
		if candidate.Info.Error != nil {
			return nil, candidate.Info.Error
		}
		cmp, err := CompareVersions(candidate.Info.Version, entry.Meta.Version)
		if err != nil {
			return nil, err
		}
		if cmp <= 0 {
			return nil, nil
		}
		nextOrigin = candidate.Origin
		doc, err = m.loadDocument(nextOrigin.Location, op.op.ctx)
		if err != nil {
			return nil, err
		}
		code = doc.text
		meta, err := InspectSource(code)
		if err != nil {
			return nil, err
		}
		if meta.ID != id || meta.Version != candidate.Info.Version {
			return nil, Invalid("更新文件的 id 或 version 与来源列表不一致")
		}
	} else {
		doc, err := m.loadDocument(origin.Location, op.op.ctx)
		if err != nil {
			return nil, err
		}
		code = doc.text
	}
	meta, err := InspectSource(code)
	if err != nil {
		return nil, err
	}
	if meta.ID != id {
		return nil, Invalid("更新文件的插件 ID 不一致")
	}
	cmp, err := CompareVersions(meta.Version, entry.Meta.Version)
	if err != nil {
		return nil, err
	}
	if cmp <= 0 {
		return nil, nil
	}
	finalOrigin := nextOrigin
	if entry.Meta.UpdateURL != nil && entry.Origin != nil {
		finalOrigin = *entry.Origin
	}
	rev := revision
	codeCopy := code
	installedVersion := entry.Meta.Version
	return &Candidate{
		Info: ImportItem{
			Key: newUUID(), ID: id, Name: meta.Name, Description: meta.Description,
			Version: meta.Version, Source: nextOrigin.Location, InstalledVersion: &installedVersion,
		},
		Origin:   finalOrigin,
		Code:     &codeCopy,
		Expected: &[2]string{id, meta.Version},
		Revision: &rev,
	}, nil
}

func (m *PluginManager) CheckUpdates(ids []string, requestID string) (UpdateCheck, error) {
	if !m.updateWorkMu.TryLock() {
		return UpdateCheck{}, NewError("RATE_LIMITED", "已有插件更新检查或安装正在运行")
	}
	defer m.updateWorkMu.Unlock()
	items, statuses, err := m.collectUpdates(ids, requestID, false)
	if err != nil {
		return UpdateCheck{}, err
	}
	if err := m.captureUpdates(items); err != nil {
		return UpdateCheck{}, err
	}
	preview := m.distribution.stage("插件更新", "选择要安装的更新。替换时会停止该插件的播放。", items, true, []SubscriptionPreview{})
	return UpdateCheck{Preview: preview, Statuses: statuses}, nil
}

func (m *PluginManager) collectUpdates(ids []string, requestID string, automatic bool) ([]Candidate, []UpdateStatus, error) {
	if len(ids) > 500 {
		return nil, nil, Invalid("更新检查超过 500 个插件")
	}
	op, err := m.distribution.begin(requestID)
	if err != nil {
		return nil, nil, err
	}
	defer op.done()
	items := []Candidate{}
	statuses := []UpdateStatus{}
	stagedBytes := 0
	for _, id := range ids {
		if automatic && !m.updater.policy().CheckOnStartup {
			break
		}
		var candidate *Candidate
		var statusErr *PluginError
		var skipped bool
		p, getErr := m.getPlugin(id)
		if getErr != nil {
			statusErr = AsPluginError(getErr)
		} else {
			p.mu.Lock()
			origin := m.updateOrigin(p.entry)
			p.mu.Unlock()
			if origin == nil {
				statusErr = NewError("UNSUPPORTED", "没有更新地址")
			} else {
				address := origin.Location
				if origin.Manifest != nil {
					address = *origin.Manifest
				}
				if automatic && !m.updater.reserve(id, address, nowMS(), true) {
					skipped = true
				} else {
					c, err := m.updateCandidate(id, op)
					if err != nil {
						statusErr = AsPluginError(err)
					} else {
						candidate = c
					}
				}
			}
		}
		if skipped {
			statuses = append(statuses, UpdateStatus{ID: id, Status: "skipped"})
			continue
		}
		status := "current"
		if statusErr != nil {
			if statusErr.Code == "CANCELLED" {
				return nil, nil, statusErr
			}
			if statusErr.Code == "UNSUPPORTED" {
				status = "noSource"
			} else {
				status = "failed"
			}
		} else if candidate != nil {
			size := 0
			if candidate.Code != nil {
				size = len(*candidate.Code)
			}
			if stagedBytes+size > 32*jsLimit {
				status = "failed"
				statusErr = Invalid("暂存更新已满，请安装本批更新后再次检查")
			} else {
				stagedBytes += size
				items = append(items, *candidate)
				status = "available"
			}
		}
		statuses = append(statuses, UpdateStatus{ID: id, Status: status, Error: statusErr})
	}
	if op.cancelled() {
		return nil, nil, Cancelled()
	}
	if err := m.updater.checksSet(statuses); err != nil {
		return nil, nil, err
	}
	return items, statuses, nil
}

func (m *PluginManager) RestorePrevious(id string) (*PluginInfo, error) {
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	revision := p.revision
	p.mu.Unlock()
	raw, err := os.ReadFile(filepath.Join(m.root, id, "plugin.previous.json"))
	if err != nil {
		return nil, err
	}
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, Invalid("恢复文件损坏")
	}
	meta, err := InspectSource(snap.Code)
	if err != nil {
		return nil, err
	}
	if meta.ID != id {
		return nil, Invalid("恢复文件身份不一致")
	}
	return m.installCode(snap.Code, snap.Entry.Source, snap.Entry.Origin, true, nil, &revision, true)
}

func normalizeSubscriptionLocation(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", Invalid("订阅地址无效")
	}
	u.Fragment = ""
	return u.String(), nil
}

var _ = http.MethodGet

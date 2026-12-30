package hpp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type PluginOrigin struct {
	Kind         string  `json:"kind"`
	Location     string  `json:"location"`
	Manifest     *string `json:"manifest,omitempty"`
	ManifestName *string `json:"manifestName,omitempty"`
}

type IndexEntry struct {
	Meta       Meta           `json:"meta"`
	Enabled    bool           `json:"enabled"`
	Source     *string        `json:"source"`
	Origin     *PluginOrigin  `json:"origin,omitempty"`
	Usable     bool           `json:"usable"`
	Settings   map[string]any `json:"settings"`
	Endpoint   any            `json:"endpoint"`
	CodeSHA256 *string        `json:"codeSha256,omitempty"`
	Methods    []string       `json:"methods,omitempty"`
}

type PluginInfo struct {
	Meta       Meta          `json:"meta"`
	Enabled    bool          `json:"enabled"`
	Source     *string       `json:"source"`
	Origin     *PluginOrigin `json:"origin,omitempty"`
	CanRestore bool          `json:"canRestore"`
	Status     string        `json:"status"`
	Methods    []string      `json:"methods"`
	Error      *PluginError  `json:"error,omitempty"`
	Endpoint   any           `json:"endpoint"`
	Revision   string        `json:"revision"`
}

type installed struct {
	mu              sync.Mutex
	entry           IndexEntry
	worker          *Worker
	draining        []*Worker
	network         *Network
	store           *Store
	logs            *LogBuffer
	err             *PluginError
	revision        string
	retired         bool
	evictedFromIdle bool
	endpointChecked bool
	lastUsed        time.Time
}

type PluginManager struct {
	root                string
	strict              *bool
	cooldown            *cooldownTracker
	webLogin            bool
	pluginsMu           sync.RWMutex
	plugins             map[string]*installed
	mutationMu          sync.Mutex
	saveMu              sync.Mutex
	evictMu             sync.Mutex
	mediaCapsMu         sync.Mutex
	mediaCaps           MediaCapabilities
	distribution        distributionState
	updater             *Updater
	updateWorkMu        sync.Mutex
	resolverPreferences *ResolverPreferences
	library             *Library
	sessionsMu          sync.Mutex
	sessions            map[string]*mediaSession
	mediaServer         mediaServer
}

func OpenManager(root string, strict *bool, webLogin bool) (*PluginManager, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	m := &PluginManager{
		root:     root,
		strict:   strict,
		cooldown: newCooldownTracker(),
		webLogin: webLogin,
		plugins:  map[string]*installed{},
		sessions: map[string]*mediaSession{},
	}
	indexPath := filepath.Join(root, "index.json")
	var entries []IndexEntry
	if raw, err := os.ReadFile(indexPath); err == nil {
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, Internal("插件索引损坏，原文件已保留")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	needsSave := false
	for _, entry := range entries {
		indexed, err := ParseMeta(entry.Meta)
		if err != nil {
			return nil, err
		}
		pluginDir := filepath.Join(root, indexed.ID)
		pluginPath := filepath.Join(pluginDir, "plugin.js")
		var entryErr *PluginError
		raw, readErr := os.ReadFile(pluginPath)
		if readErr != nil {
			entryErr = AsPluginError(readErr)
		} else {
			sha := sha256Hex(raw)
			if entry.CodeSHA256 != nil && *entry.CodeSHA256 == sha {
				entry.Meta = indexed
			} else {
				inspected, inspectErr := InspectSource(string(raw))
				if inspectErr != nil {
					entryErr = AsPluginError(inspectErr)
				} else if inspected.ID != indexed.ID {
					entryErr = Invalid("插件文件与索引身份不一致")
				} else {
					if !metaEqual(inspected, indexed) {
						entry.Usable = false
					}
					if entry.CodeSHA256 != nil {
						entry.Methods = nil
					}
					entry.Meta = inspected
					entry.CodeSHA256 = &sha
					needsSave = true
				}
			}
		}
		inst, err := newInstalled(pluginDir, entry, strict, m.cooldown)
		if err != nil {
			return nil, err
		}
		inst.err = entryErr
		m.plugins[indexed.ID] = inst
	}
	if needsSave && len(m.plugins) > 0 {
		if err := m.save(); err != nil {
			return nil, err
		}
	}
	library, err := openLibrary(filepath.Join(root, "library.json"))
	if err != nil {
		return nil, err
	}
	m.library = library
	updater, err := openUpdater(root)
	if err != nil {
		return nil, err
	}
	m.updater = updater
	prefs, err := openResolverPreferences(filepath.Join(root, "resolver-preferences.json"))
	if err != nil {
		return nil, err
	}
	m.resolverPreferences = prefs
	m.distribution.init()
	return m, nil
}

func newInstalled(dir string, entry IndexEntry, strict *bool, cooldown *cooldownTracker) (*installed, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	network, err := NewNetwork(entry.Meta, dir, strict, cooldown)
	if err != nil {
		return nil, err
	}
	store, err := OpenStore(filepath.Join(dir, "storage.json"))
	if err != nil {
		return nil, err
	}
	if entry.Settings == nil {
		entry.Settings = map[string]any{}
	}
	return &installed{
		entry:    entry,
		network:  network,
		store:    store,
		logs:     NewLogs(),
		revision: newUUID(),
		lastUsed: time.Now(),
	}, nil
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func metaEqual(a, b Meta) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return string(ra) == string(rb)
}

func (m *PluginManager) save() error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.pluginsMu.RLock()
	list := make([]*installed, 0, len(m.plugins))
	for _, p := range m.plugins {
		list = append(list, p)
	}
	m.pluginsMu.RUnlock()
	sort.Slice(list, func(i, j int) bool {
		list[i].mu.Lock()
		a := list[i].entry.Meta.ID
		list[i].mu.Unlock()
		list[j].mu.Lock()
		b := list[j].entry.Meta.ID
		list[j].mu.Unlock()
		return a < b
	})
	entries := make([]IndexEntry, 0, len(list))
	for _, p := range list {
		p.mu.Lock()
		entries = append(entries, p.entry)
		p.mu.Unlock()
	}
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return Internal("无法保存插件索引")
	}
	return atomicWrite(filepath.Join(m.root, "index.json"), raw)
}

func (m *PluginManager) getPlugin(id string) (*installed, error) {
	m.pluginsMu.RLock()
	p, ok := m.plugins[id]
	m.pluginsMu.RUnlock()
	if !ok {
		return nil, NewError("NOT_FOUND", "插件未安装")
	}
	return p, nil
}

func settingsView(entry IndexEntry) map[string]any {
	out := map[string]any{}
	for _, s := range entry.Meta.Settings {
		key, _ := s["key"].(string)
		if key == "" {
			continue
		}
		if val, ok := entry.Settings[key]; ok {
			out[key] = val
		} else if def, ok := s["default"]; ok {
			out[key] = def
		}
	}
	return out
}

func (m *PluginManager) requirements(meta Meta) error {
	supportedAPI := []string{
		"http.fetch", "storage.get", "storage.set", "storage.delete", "storage.clear", "storage.keys",
		"cookies.get", "cookies.set", "cookies.clear", "html.parse", "crypto.digest", "crypto.hmac",
		"crypto.aesEncrypt", "crypto.aesDecrypt", "crypto.rsaEncrypt", "crypto.randomBytes",
		"crypto.randomUUID", "codec.base64Encode", "codec.base64Decode", "codec.hexEncode",
		"codec.hexDecode", "codec.utf8Encode", "codec.utf8Decode", "codec.decodeText",
		"settings.get", "settings.getAll", "endpoint.url",
	}
	for _, r := range meta.Requires {
		supported := false
		switch r.Type {
		case "feature":
			if r.Name == "webview" {
				supported = m.webLogin
			} else if r.Name == "charset.legacy" {
				supported = true
			}
		case "api":
			if r.Name == "webview.open" {
				supported = m.webLogin
			} else {
				supported = slices.Contains(supportedAPI, r.Name)
			}
		}
		if !supported {
			return NewError("UNSUPPORTED", "缺少必需能力 "+r.Type+":"+r.Name)
		}
	}
	return nil
}

func stopActiveWorker(p *installed) {
	kept := p.draining[:0]
	for _, w := range p.draining {
		if !w.Exited() {
			kept = append(kept, w)
		}
	}
	p.draining = kept
	if p.worker != nil {
		p.worker.Stop()
		if !p.worker.Exited() {
			p.draining = append(p.draining, p.worker)
		}
		p.worker = nil
	}
}

func drainWorkers(p *installed) error {
	if p.worker != nil {
		p.worker.Stop()
	}
	for _, w := range p.draining {
		w.Stop()
	}
	if p.worker != nil {
		if err := p.worker.StopAndWait(context.Background()); err != nil {
			return err
		}
		p.worker = nil
	}
	for _, w := range p.draining {
		if err := w.StopAndWait(context.Background()); err != nil {
			return err
		}
	}
	p.draining = nil
	return nil
}

func (m *PluginManager) initialize(p *installed, full bool) (*Worker, error) {
	return m.initializeInner(p, full, full)
}

func (m *PluginManager) initializeInner(p *installed, full, refreshEndpoints bool) (*Worker, error) {
	if p.retired {
		return nil, Cancelled()
	}
	if !p.entry.Enabled {
		return nil, NewError("UNSUPPORTED", "插件已停用")
	}
	if !full {
		if w := p.worker; w != nil {
			if fault := w.Fault(); fault != nil {
				p.err = fault
				return nil, fault
			}
			if !w.Closed() {
				p.lastUsed = time.Now()
				return w, nil
			}
			if p.err != nil {
				return nil, p.err
			}
		}
	}
	if full {
		m.releasePluginSessions(p.entry.Meta.ID)
		p.revision = newUUID()
	}
	if err := m.requirements(p.entry.Meta); err != nil {
		p.err = AsPluginError(err)
		return nil, err
	}
	if err := drainWorkers(p); err != nil {
		return nil, err
	}
	pluginPath := filepath.Join(m.root, p.entry.Meta.ID, "plugin.js")
	raw, err := os.ReadFile(pluginPath)
	if err != nil {
		return nil, err
	}
	source := string(raw)
	sha := sha256Hex(raw)
	if p.entry.CodeSHA256 == nil || *p.entry.CodeSHA256 != sha {
		inspected, err := InspectSource(source)
		if err != nil {
			return nil, err
		}
		if inspected.ID != p.entry.Meta.ID {
			return nil, Invalid("插件文件与索引身份不一致")
		}
		if !metaEqual(inspected, p.entry.Meta) {
			if err := m.requirements(inspected); err != nil {
				p.err = AsPluginError(err)
				return nil, err
			}
			p.entry.Meta = inspected
			p.entry.Usable = false
			p.entry.Methods = nil
			network, err := NewNetwork(inspected, filepath.Join(m.root, inspected.ID), m.strict, m.cooldown)
			if err != nil {
				return nil, err
			}
			p.network = network
		}
	}
	spawn := func(endpoint any) (*Worker, error) {
		m.mediaCapsMu.Lock()
		media := m.mediaCaps
		m.mediaCapsMu.Unlock()
		return SpawnWorker(context.Background(), source, p.entry.Meta, settingsView(p.entry), endpoint,
			p.store, p.network, p.logs, media, m.webLogin)
	}
	temp, err := spawn(p.entry.Endpoint)
	if err != nil {
		return nil, err
	}
	defer func() {
		if temp != nil {
			temp.Stop()
		}
	}()
	shouldQuery := (refreshEndpoints || p.entry.Endpoint == nil) && slices.Contains(temp.Methods(), "endpoints.list")
	if shouldQuery {
		result, err := temp.call(context.Background(), newUUID(), "endpoints.list", FromJSON(map[string]any{"refresh": false}), p.entry.Meta.Budget("endpoints.list"), false)
		if err != nil {
			return nil, err
		}
		validated, err := ValidateResult("endpoints.list", result.JSON(), p.entry.Meta.AllowInsecureHTTP)
		if err != nil {
			return nil, err
		}
		arr, _ := toSlice(validated)
		if len(arr) == 0 {
			return nil, Internal("线路列表为空")
		}
		var selected any
		currentID := ""
		if cur := toMap(p.entry.Endpoint); cur != nil {
			currentID, _ = cur["id"].(string)
		}
		for _, item := range arr {
			if im := toMap(item); im != nil {
				if id, _ := im["id"].(string); id == currentID && currentID != "" {
					selected = item
					break
				}
			}
		}
		if selected == nil {
			selected = arr[0]
		}
		if !jsonEqual(selected, p.entry.Endpoint) {
			old := temp
			temp = nil
			if err := old.StopAndWait(context.Background()); err != nil {
				return nil, err
			}
			next, err := spawn(selected)
			if err != nil {
				return nil, err
			}
			temp = next
			p.entry.Endpoint = selected
		}
	}
	if refreshEndpoints || shouldQuery {
		p.endpointChecked = true
	}
	w := temp
	temp = nil
	p.entry.Methods = w.Methods()
	p.entry.CodeSHA256 = &sha
	p.worker = w
	p.evictedFromIdle = false
	p.err = nil
	p.entry.Usable = true
	p.lastUsed = time.Now()
	return w, nil
}

func jsonEqual(a, b any) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return string(ra) == string(rb)
}

func (m *PluginManager) evictIdleWorkers(keepID string) {
	m.evictMu.Lock()
	defer m.evictMu.Unlock()
	const maxActiveWorkers = 8
	type candidate struct {
		id       string
		plugin   *installed
		lastUsed time.Time
	}
	var active []candidate
	m.pluginsMu.RLock()
	for id, p := range m.plugins {
		p.mu.Lock()
		if p.worker != nil && !p.worker.Closed() && p.worker.Fault() == nil {
			active = append(active, candidate{id: id, plugin: p, lastUsed: p.lastUsed})
		}
		p.mu.Unlock()
	}
	m.pluginsMu.RUnlock()
	if len(active) <= maxActiveWorkers {
		return
	}
	sort.Slice(active, func(i, j int) bool { return active[i].lastUsed.Before(active[j].lastUsed) })
	excess := len(active) - maxActiveWorkers
	for _, c := range active {
		if excess == 0 {
			break
		}
		if c.id == keepID || m.hasActivePluginSession(c.id) {
			continue
		}
		c.plugin.mu.Lock()
		w := c.plugin.worker
		canEvict := w != nil && !w.Closed() && w.Fault() == nil && w.ActiveCalls() == 0
		if canEvict && !m.hasActivePluginSession(c.id) {
			c.plugin.worker = nil
			w.Stop()
			if !w.Exited() {
				c.plugin.draining = append(c.plugin.draining, w)
			}
			c.plugin.evictedFromIdle = true
			excess--
		}
		c.plugin.mu.Unlock()
	}
}

func infoLocked(p *installed) PluginInfo {
	err := p.err
	if err == nil && p.worker != nil {
		err = p.worker.Fault()
	}
	var methods []string
	if p.worker != nil {
		methods = p.worker.Methods()
	} else if p.entry.Methods != nil {
		methods = p.entry.Methods
	}
	if methods == nil {
		methods = []string{}
	}
	status := "unloaded"
	if !p.entry.Enabled {
		status = "disabled"
	} else if err != nil && err.Code == "UNSUPPORTED" {
		status = "incompatible"
	} else if err != nil {
		status = "failed"
	} else if p.worker != nil && !p.worker.Closed() {
		status = "ready"
	}
	return PluginInfo{
		Meta: p.entry.Meta, Enabled: p.entry.Enabled, Source: p.entry.Source, Origin: p.entry.Origin,
		Status: status, Methods: methods, Error: err, Endpoint: p.entry.Endpoint, Revision: p.revision,
	}
}

func (m *PluginManager) infoFor(p *installed) PluginInfo {
	info := infoLocked(p)
	if p.entry.Enabled && info.Error == nil {
		if err := m.requirements(p.entry.Meta); err != nil {
			info.Status = "incompatible"
			info.Error = AsPluginError(err)
		}
	}
	return info
}

func (m *PluginManager) List() ([]PluginInfo, error) {
	m.pluginsMu.RLock()
	all := make([]*installed, 0, len(m.plugins))
	for _, p := range m.plugins {
		all = append(all, p)
	}
	m.pluginsMu.RUnlock()
	type pendingDiscovery struct {
		plugin   *installed
		id       string
		revision string
		settings map[string]any
		endpoint any
		sha      *string
		reqErr   error
	}
	var pending []pendingDiscovery
	for _, p := range all {
		p.mu.Lock()
		if p.entry.Enabled && p.entry.Methods == nil && p.worker == nil && p.err == nil {
			var reqErr error
			if err := m.requirements(p.entry.Meta); err != nil {
				reqErr = err
			}
			var shaCopy *string
			if p.entry.CodeSHA256 != nil {
				v := *p.entry.CodeSHA256
				shaCopy = &v
			}
			pending = append(pending, pendingDiscovery{
				plugin: p, id: p.entry.Meta.ID, revision: p.revision,
				settings: settingsView(p.entry), endpoint: p.entry.Endpoint, sha: shaCopy, reqErr: reqErr,
			})
		}
		p.mu.Unlock()
	}
	if len(pending) > 0 {
		type discoveryResult struct {
			item    pendingDiscovery
			meta    Meta
			methods []string
			sha     string
			err     error
			hasSHA  bool
		}
		results := make([]discoveryResult, len(pending))
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for i, item := range pending {
			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				res := discoveryResult{item: item}
				if item.reqErr != nil {
					res.err = item.reqErr
					results[i] = res
					return
				}
				raw, err := os.ReadFile(filepath.Join(m.root, item.id, "plugin.js"))
				if err != nil {
					res.err = AsPluginError(err)
					results[i] = res
					return
				}
				source := string(raw)
				sha := sha256Hex(raw)
				m.mediaCapsMu.Lock()
				media := m.mediaCaps
				m.mediaCapsMu.Unlock()
				meta, methods, err := InspectWithMethods(source, item.settings, item.endpoint, media, m.webLogin)
				if err != nil {
					res.err = err
					results[i] = res
					return
				}
				if meta.ID != item.id {
					res.err = Invalid("插件文件与索引身份不一致")
					results[i] = res
					return
				}
				res.meta = meta
				res.methods = methods
				res.sha = sha
				res.hasSHA = true
				results[i] = res
			})
		}
		wg.Wait()
		updated := false
		for _, res := range results {
			item := res.item
			item.plugin.mu.Lock()
			p := item.plugin
			settingsNow := settingsView(p.entry)
			var shaNow *string
			if p.entry.CodeSHA256 != nil {
				v := *p.entry.CodeSHA256
				shaNow = &v
			}
			stillCurrent := p.entry.Enabled && p.worker == nil && p.err == nil && p.entry.Methods == nil &&
				p.revision == item.revision && jsonEqual(settingsNow, item.settings) &&
				jsonEqual(p.entry.Endpoint, item.endpoint) && sameStringPtr(shaNow, item.sha)
			if !stillCurrent {
				p.mu.Unlock()
				continue
			}
			if res.err != nil {
				p.err = AsPluginError(res.err)
				p.mu.Unlock()
				continue
			}
			if item.sha != nil && *item.sha != res.sha {
				p.mu.Unlock()
				continue
			}
			if !metaEqual(res.meta, p.entry.Meta) {
				p.mu.Unlock()
				continue
			}
			raw, err := os.ReadFile(filepath.Join(m.root, p.entry.Meta.ID, "plugin.js"))
			if err != nil || sha256Hex(raw) != res.sha {
				p.mu.Unlock()
				continue
			}
			methodsCopy := res.methods
			p.entry.Methods = methodsCopy
			shaCopy := res.sha
			p.entry.CodeSHA256 = &shaCopy
			updated = true
			p.mu.Unlock()
		}
		if updated {
			_ = m.save()
		}
	}
	out := make([]PluginInfo, 0, len(all))
	for _, p := range all {
		p.mu.Lock()
		info := m.infoFor(p)
		_, err := os.Stat(filepath.Join(m.root, p.entry.Meta.ID, "plugin.previous.json"))
		info.CanRestore = err == nil
		p.mu.Unlock()
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Meta.ID < out[j].Meta.ID })
	return out, nil
}

func sameStringPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func (m *PluginManager) InitializeEnabled() {
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	m.pluginsMu.RLock()
	list := make([]*installed, 0, len(m.plugins))
	for _, p := range m.plugins {
		list = append(list, p)
	}
	m.pluginsMu.RUnlock()
	for _, p := range list {
		var spawnedID string
		p.mu.Lock()
		if p.entry.Enabled && p.worker == nil && p.err == nil {
			id := p.entry.Meta.ID
			if _, err := m.initialize(p, true); err != nil {
				p.err = AsPluginError(err)
			} else {
				spawnedID = id
			}
		}
		p.mu.Unlock()
		if spawnedID != "" {
			m.evictIdleWorkers(spawnedID)
		}
	}
	_ = m.save()
}

func (m *PluginManager) ImportCodeMode(code string, source *string, allowDowngrade, installOnly bool) (*PluginInfo, error) {
	enabled := !installOnly
	return m.installCode(code, source, nil, allowDowngrade, &enabled, nil, false)
}

type snapshot struct {
	Code  string     `json:"code"`
	Entry IndexEntry `json:"entry"`
}

func (m *PluginManager) installCode(code string, source *string, origin *PluginOrigin, allowDowngrade bool, enabled *bool, expectedRevision *string, restoring bool) (*PluginInfo, error) {
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	meta, err := InspectSource(code)
	if err != nil {
		return nil, err
	}
	m.pluginsMu.RLock()
	existing := m.plugins[meta.ID]
	m.pluginsMu.RUnlock()
	settings := map[string]any{}
	var endpoint any = nil
	wasEnabled := true
	var previous *snapshot
	if existing != nil {
		existing.mu.Lock()
		if expectedRevision != nil && *expectedRevision != existing.revision {
			existing.mu.Unlock()
			return nil, Invalid("插件已变化，请重新检查更新")
		}
		cmp, err := CompareVersions(meta.Version, existing.entry.Meta.Version)
		if err != nil {
			existing.mu.Unlock()
			return nil, err
		}
		if cmp < 0 && !allowDowngrade {
			existing.mu.Unlock()
			return nil, Invalid("该版本更低；确认降级后再导入")
		}
		for k, v := range existing.entry.Settings {
			settings[k] = v
		}
		endpoint = cloneJSON(existing.entry.Endpoint)
		wasEnabled = existing.entry.Enabled
		if !restoring && existing.entry.Usable {
			oldCode, err := os.ReadFile(filepath.Join(m.root, meta.ID, "plugin.js"))
			if err != nil {
				existing.mu.Unlock()
				return nil, err
			}
			entryCopy := existing.entry
			entryCopy.Settings = cloneJSON(existing.entry.Settings).(map[string]any)
			previous = &snapshot{Code: string(oldCode), Entry: entryCopy}
		}
		existing.mu.Unlock()
	} else if expectedRevision != nil {
		return nil, Invalid("插件已移除，请重新导入")
	}
	if restoring {
		raw, err := os.ReadFile(filepath.Join(m.root, meta.ID, "plugin.previous.json"))
		if err != nil {
			return nil, err
		}
		var snap snapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			return nil, Invalid("恢复文件损坏")
		}
		merged := map[string]any{}
		for k, v := range snap.Entry.Settings {
			merged[k] = v
		}
		for k, v := range settings {
			merged[k] = v
		}
		settings = merged
	}
	filtered := map[string]any{}
	for k, v := range settings {
		for _, s := range meta.Settings {
			if key, _ := s["key"].(string); key == k && validateSetting(s, v) == nil {
				filtered[k] = v
				break
			}
		}
	}
	settings = filtered
	dir := filepath.Join(m.root, meta.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "plugin.js")
	if previous != nil {
		raw, err := json.Marshal(previous)
		if err != nil {
			return nil, Internal("无法保存恢复文件")
		}
		if err := atomicWrite(filepath.Join(dir, "plugin.previous.json"), raw); err != nil {
			return nil, err
		}
	}
	oldCode, oldCodeErr := os.ReadFile(file)
	finalEnabled := wasEnabled
	if enabled != nil {
		finalEnabled = *enabled
	}
	sha := sha256Hex([]byte(code))
	entry := IndexEntry{
		Meta: meta, Enabled: finalEnabled, Source: source, Origin: origin, Usable: false,
		Settings: settings, Endpoint: endpoint, CodeSHA256: &sha, Methods: nil,
	}
	var oldGuard *installed
	if existing != nil {
		existing.mu.Lock()
		oldGuard = existing
		if err := drainWorkers(oldGuard); err != nil {
			existing.mu.Unlock()
			return nil, err
		}
	}
	p, err := newInstalled(dir, entry, m.strict, m.cooldown)
	if err != nil {
		if oldGuard != nil {
			oldGuard.mu.Unlock()
		}
		return nil, err
	}
	if oldGuard != nil {
		p.store = oldGuard.store
	}
	if err := atomicWrite(file, []byte(code)); err != nil {
		if oldGuard != nil {
			oldGuard.mu.Unlock()
		}
		return nil, err
	}
	if oldGuard != nil {
		oldGuard.retired = true
		oldGuard.mu.Unlock()
	}
	m.releasePluginSessions(meta.ID)
	p.mu.Lock()
	if p.entry.Enabled {
		if _, err := m.initialize(p, true); err != nil {
			p.err = AsPluginError(err)
		}
	}
	info := m.infoFor(p)
	_, statErr := os.Stat(filepath.Join(dir, "plugin.previous.json"))
	info.CanRestore = statErr == nil
	spawned := p.worker != nil
	p.mu.Unlock()
	m.pluginsMu.Lock()
	oldExisting := m.plugins[meta.ID]
	m.plugins[meta.ID] = p
	m.pluginsMu.Unlock()
	if err := m.save(); err != nil {
		m.pluginsMu.Lock()
		m.pluginsMu.Unlock()
		p.mu.Lock()
		drainWorkers(p)
		p.mu.Unlock()
		if oldCodeErr == nil {
			_ = atomicWrite(file, oldCode)
		} else {
			_ = os.Remove(file)
		}
		if oldExisting != nil {
			oldExisting.mu.Lock()
			oldExisting.retired = false
			oldExisting.mu.Unlock()
			m.pluginsMu.Lock()
			m.plugins[meta.ID] = oldExisting
			m.pluginsMu.Unlock()
		}
		return nil, err
	}
	if spawned {
		m.evictIdleWorkers(meta.ID)
	}
	return &info, nil
}

func (m *PluginManager) Retry(id string) (*PluginInfo, error) {
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if _, err := m.initialize(p, true); err != nil {
		p.err = AsPluginError(err)
	}
	info := m.infoFor(p)
	spawned := p.worker != nil
	p.mu.Unlock()
	if spawned {
		m.evictIdleWorkers(id)
	}
	if err := m.save(); err != nil {
		return nil, err
	}
	return &info, nil
}

func (m *PluginManager) SetEnabled(id string, enabled bool) (*PluginInfo, error) {
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.entry.Enabled = enabled
	stopActiveWorker(p)
	m.releasePluginSessions(id)
	p.err = nil
	if enabled {
		if _, err := m.initialize(p, true); err != nil {
			p.err = AsPluginError(err)
		}
	}
	info := m.infoFor(p)
	spawned := p.worker != nil
	p.mu.Unlock()
	if spawned {
		m.evictIdleWorkers(id)
	}
	if err := m.save(); err != nil {
		return nil, err
	}
	return &info, nil
}

func (m *PluginManager) Remove(id string) error {
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	p, err := m.getPlugin(id)
	if err != nil {
		return err
	}
	p.mu.Lock()
	if err := drainWorkers(p); err != nil {
		p.mu.Unlock()
		return err
	}
	m.releasePluginSessions(id)
	p.mu.Unlock()
	m.pluginsMu.Lock()
	delete(m.plugins, id)
	m.pluginsMu.Unlock()
	if err := m.save(); err != nil {
		return err
	}
	target, err := filepath.EvalSymlinks(filepath.Join(m.root, id))
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(m.root)
	if err != nil {
		return err
	}
	if filepath.Dir(target) != root {
		return Invalid("插件目录越界")
	}
	return os.RemoveAll(target)
}

func (m *PluginManager) CallTransfer(id, method string, params Transfer, requestID string) (Transfer, error) {
	return m.callScoped(id, method, params, requestID, false)
}

func (m *PluginManager) callScoped(id, method string, params Transfer, requestID string, userAuth bool) (Transfer, error) {
	if requestID == "" || len(requestID) > 128 {
		return Transfer{}, Invalid("requestId 无效")
	}
	if err := validateFormParams(method, params.JSON()); err != nil {
		return Transfer{}, err
	}
	plugin, err := m.getPlugin(id)
	if err != nil {
		return Transfer{}, err
	}
	plugin.mu.Lock()
	wasUnloaded := plugin.worker == nil || plugin.worker.Closed()
	full := plugin.worker == nil && !plugin.evictedFromIdle && plugin.endpointChecked
	refreshEndpoints := plugin.entry.Endpoint == nil || !plugin.endpointChecked
	w, err := m.initializeInner(plugin, full, refreshEndpoints)
	if err != nil {
		plugin.mu.Unlock()
		return Transfer{}, err
	}
	if !slices.Contains(w.Methods(), method) {
		plugin.mu.Unlock()
		return Transfer{}, NewError("UNSUPPORTED", "插件未实现该方法")
	}
	if method == "media.resolvePlayback" || method == "live.resolve" || method == "resolver.resolve" {
		obj, ok := params.V.(map[string]Transfer)
		if params.T != "object" || !ok {
			plugin.mu.Unlock()
			return Transfer{}, Invalid("播放参数必须是对象")
		}
		codecs := w.Media().Codecs
		if codecs == nil {
			codecs = []string{}
		}
		arr := make([]any, len(codecs))
		for i, c := range codecs {
			arr[i] = c
		}
		obj["codecs"] = FromJSON(arr)
	}
	metaSnap := plugin.entry.Meta
	logs := plugin.logs
	plugin.mu.Unlock()
	if wasUnloaded {
		m.evictIdleWorkers(id)
	}
	result, err := w.call(context.Background(), requestID, method, params, metaSnap.Budget(method), userAuth && method == "auth.submit")
	if err != nil {
		pe := AsPluginError(err)
		if pe.Code == "AUTH_REQUIRED" || pe.Code == "AUTH_EXPIRED" {
			pe.PluginID = id
		}
		return Transfer{}, pe
	}
	if method == "transformResource" {
		if err := result.Validate(8 * 1024 * 1024); err != nil {
			return Transfer{}, err
		}
		return result, nil
	}
	warnings := []string{}
	validated, err := ValidateResultWithWarnings(method, result.JSON(), metaSnap.AllowInsecureHTTP, &warnings)
	for _, warning := range warnings {
		validationLog(logs, "warn", warning, requestID)
	}
	if err != nil {
		validationLog(logs, "error", AsPluginError(err).Message, requestID)
		return Transfer{}, err
	}
	return FromJSON(validated), nil
}

func (m *PluginManager) Call(id, method string, params any, requestID string) (any, error) {
	result, err := m.callScoped(id, method, FromJSON(params), requestID, false)
	if err != nil {
		return nil, err
	}
	return result.JSON(), nil
}

func (m *PluginManager) Cancel(requestID string) {
	m.distribution.cancel(requestID)
	m.pluginsMu.RLock()
	list := make([]*installed, 0, len(m.plugins))
	for _, p := range m.plugins {
		list = append(list, p)
	}
	m.pluginsMu.RUnlock()
	for _, p := range list {
		p.mu.Lock()
		w := p.worker
		p.mu.Unlock()
		if w != nil {
			w.Cancel(requestID)
		}
	}
}

func (m *PluginManager) Logs(id string) ([]any, error) {
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	logs := p.logs
	p.mu.Unlock()
	return logs.Snapshot(), nil
}

func (m *PluginManager) SettingsGet(id string) (any, error) {
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return settingsView(p.entry), nil
}

func (m *PluginManager) SettingsSet(id, key string, value any) (*PluginInfo, error) {
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	var setting map[string]any
	for _, s := range p.entry.Meta.Settings {
		if k, _ := s["key"].(string); k == key {
			setting = s
			break
		}
	}
	if setting == nil {
		p.mu.Unlock()
		return nil, Invalid("未知设置 key")
	}
	if err := validateSetting(setting, value); err != nil {
		p.mu.Unlock()
		return nil, err
	}
	p.entry.Settings[key] = value
	p.entry.Methods = nil
	m.releasePluginSessions(id)
	stopActiveWorker(p)
	if _, err := m.initialize(p, true); err != nil {
		p.err = AsPluginError(err)
	}
	info := m.infoFor(p)
	spawned := p.worker != nil
	p.mu.Unlock()
	if spawned {
		m.evictIdleWorkers(id)
	}
	if err := m.save(); err != nil {
		return nil, err
	}
	return &info, nil
}

func (m *PluginManager) EndpointSet(id, endpointID string) (*PluginInfo, error) {
	entries, err := m.Call(id, "endpoints.list", map[string]any{"refresh": false}, newUUID())
	if err != nil {
		return nil, err
	}
	arr, _ := toSlice(entries)
	var selected any
	for _, item := range arr {
		if im := toMap(item); im != nil {
			if eid, _ := im["id"].(string); eid == endpointID {
				selected = item
				break
			}
		}
	}
	if selected == nil {
		return nil, Invalid("线路 ID 不存在")
	}
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.entry.Endpoint = selected
	p.entry.Methods = nil
	p.revision = newUUID()
	m.releasePluginSessions(id)
	stopActiveWorker(p)
	if _, err := m.initialize(p, false); err != nil {
		p.err = AsPluginError(err)
	}
	info := m.infoFor(p)
	spawned := p.worker != nil
	p.mu.Unlock()
	if spawned {
		m.evictIdleWorkers(id)
	}
	if err := m.save(); err != nil {
		return nil, err
	}
	return &info, nil
}

func (m *PluginManager) EndpointList(id string, refresh bool, requestID string) (any, error) {
	revision, err := m.revision(id)
	if err != nil {
		return nil, err
	}
	endpoints, err := m.Call(id, "endpoints.list", map[string]any{"refresh": refresh}, requestID)
	if err != nil {
		return nil, err
	}
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	currentID := ""
	p.mu.Lock()
	if cur := toMap(p.entry.Endpoint); cur != nil {
		currentID, _ = cur["id"].(string)
	}
	p.mu.Unlock()
	arr, _ := toSlice(endpoints)
	var selected any
	for _, item := range arr {
		if im := toMap(item); im != nil {
			if eid, _ := im["id"].(string); eid == currentID && currentID != "" {
				selected = item
				break
			}
		}
	}
	if selected == nil && len(arr) > 0 {
		selected = arr[0]
	}
	if selected == nil {
		return nil, Internal("线路列表为空，保留原线路")
	}
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	p.mu.Lock()
	if p.revision != revision || !p.entry.Enabled {
		p.mu.Unlock()
		return nil, Cancelled()
	}
	if !jsonEqual(p.entry.Endpoint, selected) {
		m.releasePluginSessions(id)
		if p.worker != nil {
			w := p.worker
			p.worker = nil
			p.mu.Unlock()
			if err := w.StopAndWait(context.Background()); err != nil {
				return nil, err
			}
			p.mu.Lock()
		}
		p.entry.Endpoint = selected
		p.revision = newUUID()
		if _, err := m.initialize(p, false); err != nil {
			p.err = AsPluginError(err)
		}
	}
	p.mu.Unlock()
	if err := m.save(); err != nil {
		return nil, err
	}
	return endpoints, nil
}

func (m *PluginManager) EndpointProbe(id, requestID string) (any, error) {
	op, err := m.distribution.begin(requestID)
	if err != nil {
		return nil, err
	}
	defer op.done()
	endpoints, err := m.Call(id, "endpoints.list", map[string]any{"refresh": false}, requestID)
	if err != nil {
		return nil, err
	}
	network, err := m.network(id)
	if err != nil {
		return nil, err
	}
	arr, _ := toSlice(endpoints)
	type probeResult struct {
		index int
		item  map[string]any
	}
	results := make([]probeResult, len(arr))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, entry := range arr {
		em := toMap(entry)
		if em == nil {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			started := time.Now()
			rawURL, _ := em["url"].(string)
			item := map[string]any{"id": em["id"], "url": rawURL, "latencyMs": 0}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			resp, err := network.Request(ctx, strings.TrimRight(rawURL, "/")+"/", http.MethodGet, http.Header{}, nil, false, true, "api")
			item["latencyMs"] = time.Since(started).Milliseconds()
			if err != nil {
				if ctx.Err() == context.DeadlineExceeded {
					item["ok"] = false
					item["error"] = "探测超时"
				} else {
					item["ok"] = false
					item["error"] = AsPluginError(err).Message
				}
			} else {
				item["status"] = resp.StatusCode
				item["ok"] = resp.StatusCode >= 200 && resp.StatusCode < 300
				resp.Body.Close()
			}
			results[i] = probeResult{index: i, item: item}
		})
	}
	wg.Wait()
	if op.cancelled() {
		return nil, Cancelled()
	}
	sort.Slice(results, func(i, j int) bool { return results[i].index < results[j].index })
	out := make([]any, 0, len(results))
	for _, r := range results {
		if r.item != nil {
			out = append(out, r.item)
		}
	}
	return out, nil
}

func (m *PluginManager) network(id string) (*Network, error) {
	p, err := m.getPlugin(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.entry.Enabled {
		return nil, NewError("UNSUPPORTED", "插件已停用")
	}
	return p.network, nil
}

func (m *PluginManager) Meta(id string) (Meta, error) {
	p, err := m.getPlugin(id)
	if err != nil {
		return Meta{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.entry.Meta, nil
}

func (m *PluginManager) revision(id string) (string, error) {
	p, err := m.getPlugin(id)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.entry.Enabled {
		return "", Cancelled()
	}
	return p.revision, nil
}

func (m *PluginManager) ConfigureMedia(media MediaCapabilities) (bool, error) {
	if err := media.Validate(); err != nil {
		return false, err
	}
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	m.mediaCapsMu.Lock()
	if m.mediaCaps.Equal(media) {
		m.mediaCapsMu.Unlock()
		return false, nil
	}
	m.mediaCaps = media
	m.mediaCapsMu.Unlock()
	m.pluginsMu.RLock()
	list := make([]*installed, 0, len(m.plugins))
	for _, p := range m.plugins {
		list = append(list, p)
	}
	m.pluginsMu.RUnlock()
	for _, p := range list {
		p.mu.Lock()
		stopActiveWorker(p)
		m.releasePluginSessions(p.entry.Meta.ID)
		p.revision = newUUID()
		p.entry.Methods = nil
		p.evictedFromIdle = false
		p.err = nil
		p.mu.Unlock()
	}
	return true, nil
}

func (m *PluginManager) Shutdown() {
	m.pluginsMu.RLock()
	list := make([]*installed, 0, len(m.plugins))
	for _, p := range m.plugins {
		list = append(list, p)
	}
	m.pluginsMu.RUnlock()
	for _, p := range list {
		p.mu.Lock()
		if p.worker != nil {
			p.worker.Stop()
		}
		for _, w := range p.draining {
			w.Stop()
		}
		p.mu.Unlock()
	}
	m.sessionsMu.Lock()
	for id, s := range m.sessions {
		s.cancel()
		s.cancelled.Store(true)
		delete(m.sessions, id)
	}
	m.sessionsMu.Unlock()
}

package hpp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
)

type UpdatePolicy struct {
	CheckOnStartup bool `json:"checkOnStartup"`
	AutoInstall    bool `json:"autoInstall"`
}

type Subscription struct {
	ID          string `json:"id"`
	Location    string `json:"location"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type UpdateNotice struct {
	ID               string       `json:"id"`
	Name             string       `json:"name"`
	Version          string       `json:"version"`
	InstalledVersion string       `json:"installedVersion"`
	Status           string       `json:"status"`
	Error            *PluginError `json:"error,omitempty"`
}

type UpdateState struct {
	Policy        UpdatePolicy   `json:"policy"`
	Subscriptions []Subscription `json:"subscriptions"`
	Items         []UpdateNotice `json:"items"`
	Checks        []UpdateStatus `json:"checks"`
	Checking      bool           `json:"checking"`
	Changed       bool           `json:"changed"`
}

type queuedUpdate struct {
	Candidate Candidate `json:"candidate"`
	BaseHash  string    `json:"baseHash"`
	Instance  string    `json:"instance"`
}

type savedUpdates struct {
	Policy        UpdatePolicy            `json:"policy"`
	Subscriptions []Subscription          `json:"subscriptions"`
	Checked       map[string]uint64       `json:"checked"`
	Items         map[string]UpdateNotice `json:"items"`
	Checks        []UpdateStatus          `json:"checks"`
}

const dayMS = uint64(24 * 60 * 60 * 1000)

type Updater struct {
	root     string
	mu       sync.Mutex
	data     savedUpdates
	instance string
}

func openUpdater(root string) (*Updater, error) {
	data := savedUpdates{
		Subscriptions: []Subscription{},
		Checked:       map[string]uint64{},
		Items:         map[string]UpdateNotice{},
		Checks:        []UpdateStatus{},
	}
	if raw, err := os.ReadFile(filepath.Join(root, "updates.json")); err == nil {
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, Internal("插件更新记录损坏；原文件已保留")
		}
		if data.Checked == nil {
			data.Checked = map[string]uint64{}
		}
		if data.Items == nil {
			data.Items = map[string]UpdateNotice{}
		}
		if data.Subscriptions == nil {
			data.Subscriptions = []Subscription{}
		}
		if data.Checks == nil {
			data.Checks = []UpdateStatus{}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return &Updater{root: root, data: data, instance: newUUID()}, nil
}

func (u *Updater) change(fn func(*savedUpdates)) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	next := savedUpdates{
		Policy:        u.data.Policy,
		Subscriptions: append([]Subscription(nil), u.data.Subscriptions...),
		Checked:       map[string]uint64{},
		Items:         map[string]UpdateNotice{},
		Checks:        append([]UpdateStatus(nil), u.data.Checks...),
	}
	for k, v := range u.data.Checked {
		next.Checked[k] = v
	}
	for k, v := range u.data.Items {
		next.Items[k] = v
	}
	fn(&next)
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(u.root, "updates.json"), raw); err != nil {
		return err
	}
	u.data = next
	return nil
}

func (u *Updater) State() UpdateState {
	u.mu.Lock()
	defer u.mu.Unlock()
	items := make([]UpdateNotice, 0, len(u.data.Items))
	keys := make([]string, 0, len(u.data.Items))
	for k := range u.data.Items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		items = append(items, u.data.Items[k])
	}
	return UpdateState{
		Policy:        u.data.Policy,
		Subscriptions: append([]Subscription{}, u.data.Subscriptions...),
		Items:         items,
		Checks:        append([]UpdateStatus{}, u.data.Checks...),
	}
}

func (u *Updater) policy() UpdatePolicy {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.data.Policy
}

func (u *Updater) policySet(policy UpdatePolicy) error {
	return u.change(func(s *savedUpdates) { s.Policy = policy })
}

func (u *Updater) checksSet(checks []UpdateStatus) error {
	if checks == nil {
		checks = []UpdateStatus{}
	}
	return u.change(func(s *savedUpdates) { s.Checks = checks })
}

func (u *Updater) subscriptionRemove(id string) error {
	return u.change(func(s *savedUpdates) {
		kept := s.Subscriptions[:0]
		for _, sub := range s.Subscriptions {
			if sub.ID != id {
				kept = append(kept, sub)
			}
		}
		s.Subscriptions = kept
	})
}

func (u *Updater) subscriptionGet(id string) (Subscription, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, sub := range u.data.Subscriptions {
		if sub.ID == id {
			return sub, nil
		}
	}
	return Subscription{}, NewError("NOT_FOUND", "订阅已移除")
}

func (u *Updater) subscriptionSave(preview SubscriptionPreview) error {
	location, err := normalizeSubscriptionLocation(preview.Location)
	if err != nil {
		return err
	}
	return u.change(func(s *savedUpdates) {
		for i := range s.Subscriptions {
			if s.Subscriptions[i].Location == location {
				s.Subscriptions[i].Name = preview.Name
				s.Subscriptions[i].Description = preview.Description
				return
			}
		}
		s.Subscriptions = append(s.Subscriptions, Subscription{
			ID: newUUID(), Location: location, Name: preview.Name, Description: preview.Description,
		})
	})
}

func (u *Updater) notice(id, status string, err *PluginError) error {
	return u.change(func(s *savedUpdates) {
		if item, ok := s.Items[id]; ok {
			item.Status = status
			item.Error = err
			s.Items[id] = item
		}
	})
}

func (u *Updater) reserve(id, address string, now uint64, automatic bool) bool {
	keyRaw, _ := json.Marshal([]string{id, address})
	key := string(keyRaw)
	u.mu.Lock()
	defer u.mu.Unlock()
	if automatic {
		if last, ok := u.data.Checked[key]; ok && now >= last && now-last < dayMS {
			return false
		}
		if last, ok := u.data.Checked[key]; ok && now < last {
			return false
		}
	}
	_ = u.change(func(s *savedUpdates) { s.Checked[key] = now })
	return true
}

func (u *Updater) queuePath(id string) string {
	return filepath.Join(u.root, ".updates", id+".json")
}

func (m *PluginManager) UpdateState() UpdateState {
	state := m.updater.State()
	if m.updateWorkMu.TryLock() {
		m.updateWorkMu.Unlock()
		state.Checking = false
	} else {
		state.Checking = true
	}
	return state
}

func (m *PluginManager) RefreshUpdateState() (UpdateState, error) {
	type idVersion struct {
		id      string
		version string
	}
	m.pluginsMu.RLock()
	plugins := make([]idVersion, 0, len(m.plugins))
	for _, p := range m.plugins {
		p.mu.Lock()
		plugins = append(plugins, idVersion{id: p.entry.Meta.ID, version: p.entry.Meta.Version})
		p.mu.Unlock()
	}
	m.pluginsMu.RUnlock()
	m.updater.mu.Lock()
	next := map[string]UpdateNotice{}
	for k, v := range m.updater.data.Items {
		next[k] = v
	}
	m.updater.mu.Unlock()
	changed := false
	for id, item := range next {
		var installed *idVersion
		for i := range plugins {
			if plugins[i].id == item.ID {
				installed = &plugins[i]
				break
			}
		}
		if installed == nil {
			delete(next, id)
			_ = os.Remove(m.updater.queuePath(id))
			changed = true
			continue
		}
		if item.Status == "available" || item.Status == "deferred" {
			cmp, err := CompareVersions(installed.version, item.Version)
			if err != nil {
				return UpdateState{}, err
			}
			if cmp >= 0 {
				item.Status = "current"
				item.Error = nil
				next[id] = item
				changed = true
			}
		}
	}
	if changed {
		if err := m.updater.change(func(s *savedUpdates) { s.Items = next }); err != nil {
			return UpdateState{}, err
		}
	}
	return m.UpdateState(), nil
}

func (m *PluginManager) UpdatePolicySet(policy UpdatePolicy) (UpdateState, error) {
	if err := m.updater.policySet(policy); err != nil {
		return UpdateState{}, err
	}
	return m.UpdateState(), nil
}

func (m *PluginManager) SubscriptionRemove(id string) (UpdateState, error) {
	if err := m.updater.subscriptionRemove(id); err != nil {
		return UpdateState{}, err
	}
	return m.UpdateState(), nil
}

func (m *PluginManager) SubscriptionSave(token, location string) (UpdateState, error) {
	m.distribution.mu.Lock()
	pending, ok := m.distribution.pending[token]
	if ok && nowMS() < uint64(pending.Created.UnixMilli())+900_000 {
		var found *SubscriptionPreview
		for i := range pending.Subscriptions {
			if pending.Subscriptions[i].Location == location {
				found = &pending.Subscriptions[i]
				break
			}
		}
		m.distribution.mu.Unlock()
		if found != nil {
			if err := m.updater.subscriptionSave(*found); err != nil {
				return UpdateState{}, err
			}
			return m.UpdateState(), nil
		}
	} else {
		m.distribution.mu.Unlock()
	}
	return UpdateState{}, Invalid("只能保存当前预览中的远程插件列表")
}

func (m *PluginManager) DismissUpdate(id string) (UpdateState, error) {
	if err := m.updater.change(func(s *savedUpdates) { delete(s.Items, id) }); err != nil {
		return UpdateState{}, err
	}
	_ = os.Remove(m.updater.queuePath(id))
	return m.UpdateState(), nil
}

func (m *PluginManager) SubscriptionRefresh(id, requestID string) (ImportPreview, error) {
	sub, err := m.updater.subscriptionGet(id)
	if err != nil {
		return ImportPreview{}, err
	}
	return m.PreviewImport([]string{sub.Location}, requestID)
}

func (m *PluginManager) captureUpdates(candidates []Candidate) error {
	if len(candidates) == 0 {
		return nil
	}
	m.mutationMu.Lock()
	defer m.mutationMu.Unlock()
	var notices []UpdateNotice
	for _, candidate := range candidates {
		p, err := m.getPlugin(candidate.Info.ID)
		if err != nil {
			return err
		}
		p.mu.Lock()
		if candidate.Revision == nil || *candidate.Revision != p.revision {
			p.mu.Unlock()
			continue
		}
		base, err := os.ReadFile(filepath.Join(m.root, candidate.Info.ID, "plugin.js"))
		if err != nil {
			p.mu.Unlock()
			return err
		}
		queued := queuedUpdate{Candidate: candidate, BaseHash: sha256Hex(base), Instance: m.updater.instance}
		raw, _ := json.Marshal(queued)
		if err := atomicWrite(m.updater.queuePath(candidate.Info.ID), raw); err != nil {
			p.mu.Unlock()
			return err
		}
		notices = append(notices, UpdateNotice{
			ID: candidate.Info.ID, Name: candidate.Info.Name, Version: candidate.Info.Version,
			InstalledVersion: p.entry.Meta.Version, Status: "available",
		})
		p.mu.Unlock()
	}
	return m.updater.change(func(s *savedUpdates) {
		for _, notice := range notices {
			s.Items[notice.ID] = notice
		}
	})
}

func (m *PluginManager) StartupUpdates(requestID string) (UpdateState, error) {
	if !m.updateWorkMu.TryLock() {
		return m.UpdateState(), nil
	}
	defer m.updateWorkMu.Unlock()
	if m.updater.policy().CheckOnStartup {
		m.pluginsMu.RLock()
		ids := make([]string, 0, len(m.plugins))
		for _, p := range m.plugins {
			p.mu.Lock()
			ids = append(ids, p.entry.Meta.ID)
			p.mu.Unlock()
		}
		m.pluginsMu.RUnlock()
		items, _, err := m.collectUpdates(ids, requestID, true)
		if err != nil {
			return UpdateState{}, err
		}
		if err := m.captureUpdates(items); err != nil {
			return UpdateState{}, err
		}
	}
	changed, err := m.applyPendingInner(nil, requestID, true)
	if err != nil {
		return UpdateState{}, err
	}
	state, err := m.RefreshUpdateState()
	if err != nil {
		return UpdateState{}, err
	}
	state.Changed = changed
	return state, nil
}

func (m *PluginManager) ApplyPendingUpdates(ids []string, requestID string, automatic bool) (UpdateState, error) {
	if !m.updateWorkMu.TryLock() {
		return m.UpdateState(), nil
	}
	defer m.updateWorkMu.Unlock()
	changed, err := m.applyPendingInner(ids, requestID, automatic)
	if err != nil {
		return UpdateState{}, err
	}
	state, err := m.RefreshUpdateState()
	if err != nil {
		return UpdateState{}, err
	}
	state.Changed = changed
	return state, nil
}

func (m *PluginManager) applyPendingInner(ids []string, requestID string, automatic bool) (bool, error) {
	if automatic && !m.updater.policy().AutoInstall {
		return false, nil
	}
	items := []UpdateNotice{}
	for _, item := range m.updater.State().Items {
		if (item.Status == "available" || item.Status == "deferred") && (len(ids) == 0 || slices.Contains(ids, item.ID)) {
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		return false, nil
	}
	op, err := m.distribution.begin(requestID)
	if err != nil {
		return false, err
	}
	defer op.done()
	if automatic {
		gateLocked := m.updateWorkMu.TryLock()
		if gateLocked {
			m.updateWorkMu.Unlock()
		}
		if m.hasPlayback() {
			for _, item := range items {
				_ = m.updater.notice(item.ID, "deferred", nil)
			}
			return false, nil
		}
	}
	changed := false
	for _, item := range items {
		if op.cancelled() {
			return false, Cancelled()
		}
		if automatic && !m.updater.policy().AutoInstall {
			break
		}
		err := func() error {
			raw, err := os.ReadFile(m.updater.queuePath(item.ID))
			if err != nil {
				return err
			}
			var queued queuedUpdate
			if err := json.Unmarshal(raw, &queued); err != nil {
				return Invalid("暂存更新损坏，请重新检查")
			}
			p, err := m.getPlugin(item.ID)
			if err != nil {
				return err
			}
			p.mu.Lock()
			version := p.entry.Meta.Version
			revision := p.revision
			p.mu.Unlock()
			cmp, err := CompareVersions(version, item.Version)
			if err != nil {
				return err
			}
			if cmp >= 0 {
				return errNoChange{}
			}
			base, err := os.ReadFile(filepath.Join(m.root, item.ID, "plugin.js"))
			if err != nil {
				return err
			}
			if queued.Candidate.Info.ID != item.ID || queued.Candidate.Info.Version != item.Version || queued.BaseHash != sha256Hex(base) {
				return Invalid("插件已变化，请重新检查更新")
			}
			if queued.Instance != m.updater.instance {
				queued.Candidate.Revision = &revision
			}
			candidate := queued.Candidate
			if candidate.Code == nil {
				return Invalid("暂存更新缺少文件")
			}
			meta, err := InspectSource(*candidate.Code)
			if err != nil {
				return err
			}
			if meta.ID != item.ID || meta.Version != item.Version {
				return Invalid("暂存更新身份不一致")
			}
			source := candidate.Origin.Location
			if candidate.Origin.Manifest != nil {
				source = *candidate.Origin.Manifest
			}
			_, err = m.installCode(*candidate.Code, &source, &candidate.Origin, false, nil, candidate.Revision, false)
			return err
		}()
		if err != nil {
			if _, skip := err.(errNoChange); skip {
				_ = m.updater.notice(item.ID, "current", nil)
				_ = os.Remove(m.updater.queuePath(item.ID))
				continue
			}
			pe := AsPluginError(err)
			if pe.Code == "CANCELLED" {
				return changed, pe
			}
			_ = m.updater.notice(item.ID, "failed", pe)
			_ = os.Remove(m.updater.queuePath(item.ID))
			continue
		}
		changed = true
		_ = m.updater.notice(item.ID, "installed", nil)
		_ = os.Remove(m.updater.queuePath(item.ID))
	}
	return changed, nil
}

type errNoChange struct{}

func (errNoChange) Error() string { return "current" }

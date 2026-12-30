package hpp

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestManager(t *testing.T, strict bool) (*PluginManager, string) {
	t.Helper()
	dir := t.TempDir()
	m, err := OpenManager(dir, &strict, false)
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	t.Cleanup(m.Shutdown)
	return m, dir
}

func samplePlugin(id, version string) string {
	return fmt.Sprintf(`export const meta={id:"%s",name:"Fixture %s",version:"%s",protocol:1};
export default hg => ({
  media: {
    getDetail({id}) { return {id, title:"Title "+id, playlists:[{id:"main", episodes:[{id:"e1", index:1}]}]}; },
    resolvePlayback() { return {streams:[{url:"https://fixture.invalid/a.mp4", format:"progressive"}]}; }
  },
  search: { search({query}) { return {items:[{id:"1", title:query}]}; } }
});`, id, id, version)
}

func TestImportListCallAndReload(t *testing.T) {
	m, _ := newTestManager(t, true)
	info, err := m.ImportCodeMode(samplePlugin("fixture.lazy", "1.0.0"), nil, false, false)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if info.Status != "ready" || !info.Enabled {
		t.Fatalf("unexpected info: status=%s details=%#v err=%v", info.Status, hppDetails(info.Error), info.Error)
	}
	if !containsString(info.Methods, "search.search") || !containsString(info.Methods, "media.resolvePlayback") {
		t.Fatalf("methods missing: %v", info.Methods)
	}
	listed, err := m.List()
	if err != nil || len(listed) != 1 {
		t.Fatalf("list: %v %+v", err, listed)
	}
	result, err := m.Call("fixture.lazy", "search.search", map[string]any{"query": "hi"}, "req-1")
	if err != nil {
		t.Fatalf("call: %v details=%#v", err, hppDetails(err))
	}
	items, _ := toSlice(toMap(result)["items"])
	if len(items) != 1 || toMap(items[0])["title"] != "hi" {
		t.Fatalf("unexpected result: %#v", result)
	}
	// Invalid result shape must be rejected by validation.
	_, err = m.Call("fixture.lazy", "media.getDetail", map[string]any{"id": ""}, "req-2")
	if err == nil {
		t.Fatal("expected validation error for empty id")
	}
}

func TestPluginHTTPFetchAndMediaProxy(t *testing.T) {
	var serverURL string
	segmentPayload := []byte("0123456789abcdef")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("hello " + r.URL.Query().Get("q")))
		case "/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		case "/seg0.ts":
			http.ServeContent(w, r, "seg0.ts", time.Time{}, strings.NewReader(string(segmentPayload)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	serverURL = server.URL

	plugin := fmt.Sprintf(`export const meta={id:"fixture.net",name:"Fixture Net",version:"1.0.0",protocol:1,allowInsecureHttp:true};
export default hg => ({
  media: {
    async getDetail({id}) { return {id, title:"T", playlists:[{id:"main", episodes:[{id:"e1", index:1}]}]}; },
    async resolvePlayback() { return {streams:[{url:"%s/index.m3u8", format:"hls"}]}; }
  },
  search: { async search({query}) {
    const r = await hg.http.fetch({url:"%s/search", query:{q:query}});
    const sub = await hg.storage.get("seen");
    await hg.storage.set("seen", (sub || 0) + 1);
    return {items:[{id:"1", title:r.data}]};
  } }
});`, serverURL, serverURL)

	m, _ := newTestManager(t, false)
	if _, err := m.ImportCodeMode(plugin, nil, false, false); err != nil {
		t.Fatalf("import: %v", err)
	}
	result, err := m.Call("fixture.net", "search.search", map[string]any{"query": "world"}, "req-http")
	if err != nil {
		t.Fatalf("search call: %v", err)
	}
	items, _ := toSlice(toMap(result)["items"])
	if len(items) != 1 || toMap(items[0])["title"] != "hello world" {
		t.Fatalf("unexpected fetch result: %#v", result)
	}
	// Second call sees persisted storage value.
	result2, err := m.Call("fixture.net", "search.search", map[string]any{"query": "again"}, "req-http-2")
	if err != nil {
		t.Fatalf("second search call: %v", err)
	}
	items2, _ := toSlice(toMap(result2)["items"])
	if toMap(items2[0])["title"] != "hello again" {
		t.Fatalf("unexpected second result: %#v", result2)
	}

	prepared, err := m.PrepareContentSelected("fixture.net", "media.resolvePlayback", map[string]any{"mediaId": "m1", "episodeId": "e1", "reason": "play"}, PlaybackSelection{}, "req-prepare")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prepared.Format != "hls" || !strings.Contains(prepared.URL, "/hpp/") {
		t.Fatalf("unexpected prepared: %+v", prepared)
	}
	resp, err := http.Get(prepared.URL)
	if err != nil {
		t.Fatalf("proxy get: %v", err)
	}
	body := make([]byte, 4096)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	m3u8 := string(body[:n])
	if !strings.Contains(m3u8, "#EXTM3U") || strings.Contains(m3u8, "\nseg0.ts") {
		t.Fatalf("playlist not rewritten: %q", m3u8)
	}
	var segURL string
	for _, line := range strings.Split(m3u8, "\n") {
		if strings.HasPrefix(line, "http://127.0.0.1") {
			segURL = strings.TrimSpace(line)
		}
	}
	if segURL == "" {
		t.Fatalf("no segment URL in %q", m3u8)
	}
	req, _ := http.NewRequest(http.MethodGet, segURL, nil)
	req.Header.Set("Range", "bytes=2-5")
	segResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("segment: %v", err)
	}
	segBody := make([]byte, 64)
	sn, _ := segResp.Body.Read(segBody)
	segResp.Body.Close()
	if segResp.StatusCode != http.StatusPartialContent || string(segBody[:sn]) != "2345" {
		t.Fatalf("bad range response: %d %q", segResp.StatusCode, string(segBody[:sn]))
	}
}

func TestStoreLibraryAndResolverPreferences(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "storage.json"))
	if err != nil {
		t.Fatal(err)
	}
	params := FromJSON(map[string]any{"key": "k", "value": "v"})
	if _, err := store.Operation("set", params); err != nil {
		t.Fatal(err)
	}
	got, err := store.Operation("get", FromJSON(map[string]any{"key": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	fields, _ := got.V.(map[string]Transfer)
	if fields["found"].V != true || fields["value"].JSON() != "v" {
		t.Fatalf("unexpected store value: %#v", got.JSON())
	}

	lib, err := openLibrary(filepath.Join(dir, "library.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Operation("put", map[string]any{
		"pluginId": "p1", "item": map[string]any{"id": "m1", "title": "T"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Operation("progress.set", map[string]any{
		"pluginId": "p1", "mediaId": "m1", "episodeId": "e1", "positionSec": 12.5,
	}); err != nil {
		t.Fatal(err)
	}
	list, err := lib.Operation("list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.([]any)) != 1 {
		t.Fatalf("library list: %#v", list)
	}
	_ = os.RemoveAll(dir)
}

func TestStrictTargetPolicy(t *testing.T) {
	for _, raw := range []string{"http://127.0.0.1/x", "http://localhost/x", "https://10.0.0.1/x"} {
		if _, err := ParseTargetWithMode(raw, true); err == nil {
			t.Fatalf("expected strict block for %s", raw)
		}
		if _, err := ParseTargetWithMode(raw, false); err != nil {
			t.Fatalf("relaxed should allow %s: %v", raw, err)
		}
	}
	if _, err := ParseTargetWithMode("https://example.com/x", true); err != nil {
		t.Fatalf("public https blocked: %v", err)
	}
}

func hppDetails(err error) any {
	pe, ok := err.(*PluginError)
	if !ok {
		return nil
	}
	return pe.Details
}

func TestDistributionPreviewApplyAndRestore(t *testing.T) {
	m, dir := newTestManager(t, true)
	v1 := samplePlugin("fixture.dist", "1.0.0")
	v2 := samplePlugin("fixture.dist", "2.0.0")
	file := filepath.Join(dir, "fixture.js")
	if err := os.WriteFile(file, []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}
	preview, err := m.PreviewImport([]string{file}, "dist-preview-1")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(preview.Items) != 1 || preview.Items[0].ID != "fixture.dist" {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	report, err := m.ApplyImport(preview.Token, []string{preview.Items[0].Key}, false, false, "dist-apply-1")
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(report.Items) != 1 || report.Items[0].Plugin == nil || report.Items[0].Plugin.Meta.Version != "1.0.0" {
		t.Fatalf("unexpected report: %+v", report.Items)
	}
	if err := os.WriteFile(file, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	preview2, err := m.PreviewImport([]string{file}, "dist-preview-2")
	if err != nil {
		t.Fatalf("preview2: %v", err)
	}
	if preview2.Items[0].InstalledVersion == nil || *preview2.Items[0].InstalledVersion != "1.0.0" {
		t.Fatalf("missing installed version: %+v", preview2.Items[0])
	}
	if _, err := m.ApplyImport(preview2.Token, []string{preview2.Items[0].Key}, false, false, "dist-apply-2"); err != nil {
		t.Fatalf("apply2: %v", err)
	}
	restored, err := m.RestorePrevious("fixture.dist")
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if restored.Meta.Version != "1.0.0" || !restored.CanRestore {
		t.Fatalf("unexpected restored: %+v", restored)
	}
}

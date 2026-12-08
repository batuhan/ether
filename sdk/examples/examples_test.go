package examples_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/kit"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

type fixtureHost struct {
	plugins.Host
	kv                   map[string][]byte
	folders              map[string][]plugins.FolderEntry
	channel, guide, boot []byte
	settings             map[string]any
}

func (h *fixtureHost) Settings(_ context.Context) (map[string]any, error) {
	if h.settings != nil {
		return h.settings, nil
	}
	return map[string]any{}, nil
}
func (h *fixtureHost) KVGet(_ context.Context, k string) ([]byte, bool, error) {
	v, ok := h.kv[k]
	return v, ok, nil
}
func (h *fixtureHost) KVPut(_ context.Context, k string, v []byte) error { h.kv[k] = v; return nil }
func (h *fixtureHost) KVDelete(_ context.Context, k string) error        { delete(h.kv, k); return nil }
func (h *fixtureHost) KVList(_ context.Context, p string) ([]string, error) {
	var out []string
	for k := range h.kv {
		if strings.HasPrefix(k, p) {
			out = append(out, k)
		}
	}
	return out, nil
}
func (h *fixtureHost) KVUsage(context.Context) (plugins.KVUsage, error) {
	var used int64
	for _, v := range h.kv {
		used += int64(len(v))
	}
	keys := int64(len(h.kv))
	return plugins.KVUsage{Bytes: used + keys*plugins.KVKeyChargeBytes, Keys: keys, QuotaBytes: plugins.KVQuotaBytes, QuotaKeys: plugins.KVQuotaKeys}, nil
}
func (h *fixtureHost) FoldersRoots(context.Context) ([]string, error) {
	return []string{"/media", "/shows"}, nil
}
func (h *fixtureHost) FoldersList(_ context.Context, root, path string, options ...plugins.FolderListOptions) (plugins.FolderPage, error) {
	if path != "" {
		root += "/" + path
	}
	return plugins.FolderPage{Entries: append([]plugins.FolderEntry{}, h.folders[root]...)}, nil
}
func (h *fixtureHost) FoldersStat(_ context.Context, root, path string) (plugins.FolderEntry, error) {
	return plugins.FolderEntry{Path: path}, nil
}
func (h *fixtureHost) CatalogSearch(_ context.Context, q string, _, _ int) (json.RawMessage, error) {
	if q == "Example Movie" {
		return json.RawMessage(`{"titles":[{"id":1,"tmdbId":10,"title":"Example Movie","type":"movie","year":2001}]}`), nil
	}
	if q == "Example Show" {
		return json.RawMessage(`{"titles":[{"id":2,"tmdbId":20,"title":"Example Show","type":"show"}]}`), nil
	}
	return json.RawMessage(`{"titles":[]}`), nil
}
func (h *fixtureHost) HTTPFetch(_ context.Context, r plugins.FetchRequest) (plugins.FetchResponse, error) {
	v := h.guide
	if strings.Contains(r.URL, "boot.pluto.tv") {
		v = h.boot
	}
	if strings.Contains(r.URL, "channels.json") {
		v = h.channel
	}
	return plugins.FetchResponse{Status: 200, Body: v}, nil
}
func (h *fixtureHost) Log(context.Context, string, string, map[string]any) error { return nil }
func fixture(t *testing.T, p string) []byte {
	t.Helper()
	b, e := os.ReadFile(p)
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func TestExamplesPackAndRunHosted(t *testing.T) {
	for _, name := range []string{"local-folders", "pluto-tv"} {
		t.Run(name, func(t *testing.T) {
			pkg, err := kit.LoadDir(name)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := kit.Pack(pkg)
			if err != nil {
				t.Fatal(err)
			}
			packed, err := kit.LoadPkgBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			if packed.Manifest.Ether.Runtime.Entry != "dist/plugin.js" {
				t.Fatal("SDK entry was not bundled")
			}
			h := &fixtureHost{kv: map[string][]byte{}}
			if name == "local-folders" {
				if err = json.Unmarshal(fixture(t, "local-folders/tests/fixtures/folders.json"), &h.folders); err != nil {
					t.Fatal(err)
				}
			} else {
				h.channel = fixture(t, "pluto-tv/tests/fixtures/channels.json")
				h.guide = fixture(t, "pluto-tv/tests/fixtures/guide.json")
				h.boot = fixture(t, "pluto-tv/tests/fixtures/boot.json")
			}
			engine := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
			defer engine.Close()
			rt, err := plugins.HostedRuntimeFactory(engine)(plugins.Installed{ID: packed.Manifest.ID, Manifest: packed.Manifest, Host: h, Files: func(p string) ([]byte, bool) { v, ok := packed.Files[p]; return v, ok }})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			call := func(method, path, body string) plugins.Response {
				t.Helper()
				r, e := rt.Call(context.Background(), plugins.Request{Method: method, Path: path, Body: json.RawMessage(body)})
				if e != nil || r.Status != 200 {
					t.Fatalf("%s: %d %s %v", path, r.Status, r.Body, e)
				}
				return r
			}
			if name == "local-folders" {
				call("POST", "/ether/job/scan", `{}`)
				r := call("GET", "/stream/movie/tmdb%3A10.json", "")
				if !strings.Contains(string(r.Body), "/media/Example Movie (2001)/Example.Movie.2001.1080p.mkv") {
					t.Fatalf("movie stream: %s", r.Body)
				}
				r = call("GET", "/stream/series/tmdb%3A20%3A1%3A2.json", "")
				if !strings.Contains(string(r.Body), "/shows/Example Show/Season 1/Example.Show.S01E02.1080p.mkv") {
					t.Fatalf("episode stream: %s", r.Body)
				}
			} else {
				r := call("GET", "/ether/channels.json", "")
				if !strings.Contains(string(r.Body), "Bloomberg TV+") {
					t.Fatalf("channels: %s", r.Body)
				}
				r = call("GET", "/ether/guide/62b976b93279cb000772c6f9.json", "")
				if !strings.Contains(string(r.Body), "Bloomberg TV+") {
					t.Fatalf("guide: %s", r.Body)
				}
				r = call("GET", "/stream/tv/62b976b93279cb000772c6f9.json", "")
				if !strings.Contains(string(r.Body), "fixture-token") {
					t.Fatalf("stream: %s", r.Body)
				}
			}
		})
	}
}

func TestStudioExamplesPackAndConform(t *testing.T) {
	for _, name := range []string{"tvmaze", "october-after-dark", "canada-live", "easydebrid", "travel-mode", "movie-night", "english-dubs", "smart-lights", "sports", "news-desk"} {
		t.Run(name, func(t *testing.T) {
			pkg, err := kit.LoadDir(name)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := kit.Pack(pkg)
			if err != nil {
				t.Fatal(err)
			}
			packed, err := kit.LoadPkgBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			report := kit.Check(context.Background(), packed)
			if !report.OK {
				t.Fatalf("install conformance: %+v", report.Errors)
			}
		})
	}
}

func (fixtureHost) FoldersHash(context.Context, string, string, ...plugins.FolderHashOptions) (plugins.FolderHash, error) {
	return plugins.FolderHash{}, nil
}

func (fixtureHost) FoldersHashStart(context.Context, string, string, ...plugins.FolderHashOptions) (plugins.FolderHashJob, error) {
	return plugins.FolderHashJob{}, nil
}

func (fixtureHost) FoldersFrame(context.Context, string, string, plugins.FolderFrameOptions) (plugins.FolderFrame, error) {
	return plugins.FolderFrame{}, fmt.Errorf("folders.frame requires the hosted runtime")
}

func (fixtureHost) FoldersHashPoll(context.Context, string) (plugins.FolderHashJob, error) {
	return plugins.FolderHashJob{}, nil
}

func (fixtureHost) FoldersHashCancel(context.Context, string) (plugins.FolderHashJob, error) {
	return plugins.FolderHashJob{}, nil
}

// The news desk answers its screen's sources and action inside the real
// hosted runtime: images as package assets, follows kept per viewer.
func TestNewsDeskScreenRoutes(t *testing.T) {
	pkg, err := kit.LoadDir("news-desk")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kit.Pack(pkg)
	if err != nil {
		t.Fatal(err)
	}
	packed, err := kit.LoadPkgBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	h := &fixtureHost{kv: map[string][]byte{}}
	engine := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer engine.Close()
	rt, err := plugins.HostedRuntimeFactory(engine)(plugins.Installed{ID: packed.Manifest.ID, Manifest: packed.Manifest, Host: h, Files: func(p string) ([]byte, bool) { v, ok := packed.Files[p]; return v, ok }})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	call := func(path, body string) string {
		t.Helper()
		r, e := rt.Call(context.Background(), plugins.Request{Method: "POST", Path: path, Body: json.RawMessage(body), Headers: map[string]string{"X-Ether-Viewer": "7"}})
		if e != nil || r.Status != 200 {
			t.Fatalf("%s: %d %s %v", path, r.Status, r.Body, e)
		}
		return string(r.Body)
	}
	front := call("/ether/v1/screens/desk/sources/front", `{"args":{"topic":"tech"},"page":"index","locale":"en","tz":"UTC"}`)
	if !strings.Contains(front, `"$image":"asset:assets/story.svg"`) || !strings.Contains(front, "Technology") {
		t.Fatalf("front = %s", front)
	}
	act := call("/ether/v1/screens/desk/actions/follow-topic", `{"args":{"topic":"tech","on":true},"page":"index","params":{"topic":"tech"},"locale":"en","tz":"UTC"}`)
	if !strings.Contains(act, `"followsTopic":true`) {
		t.Fatalf("action = %s", act)
	}
	mine := call("/ether/v1/screens/desk/sources/following", `{"args":{"topic":"tech"},"page":"index","locale":"en","tz":"UTC"}`)
	if !strings.Contains(mine, `"followsTopic":true`) {
		t.Fatalf("following = %s", mine)
	}
}

// putioHost answers the put.io plugin's host calls: a sealed OAuth token,
// a two-title catalogue and a one-page whole-account listing.
type putioHost struct {
	fixtureHost
	secrets map[string]string
	fetched []plugins.FetchRequest
}

func (h *putioHost) SecretGet(_ context.Context, name string) (string, error) {
	return h.secrets[name], nil
}
func (h *putioHost) SecretSet(_ context.Context, name, value string, _ int64) error {
	h.secrets[name] = value
	return nil
}
func (h *putioHost) SecretDelete(_ context.Context, name string) error {
	delete(h.secrets, name)
	return nil
}
func (h *putioHost) CatalogSearch(_ context.Context, q string, _, _ int) (json.RawMessage, error) {
	switch q {
	case "Arrival":
		return json.RawMessage(`{"titles":[{"id":1,"tmdbId":329865,"title":"Arrival","type":"movie","year":2016}]}`), nil
	case "Severance":
		return json.RawMessage(`{"titles":[{"id":2,"tmdbId":95396,"title":"Severance","type":"show","year":2022}]}`), nil
	}
	return json.RawMessage(`{"titles":[]}`), nil
}
func (h *putioHost) HTTPFetch(_ context.Context, r plugins.FetchRequest) (plugins.FetchResponse, error) {
	h.fetched = append(h.fetched, r)
	if strings.Contains(r.URL, "/account/info") {
		return plugins.FetchResponse{Status: 200, Body: []byte(`{"info":{"username":"me","download_token":"dl-secret"}}`)}, nil
	}
	if !strings.Contains(r.URL, "/files/list/continue") {
		return plugins.FetchResponse{Status: 200, Body: []byte(`{"files":[
		{"id":10,"parent_id":0,"name":"Arrival (2016)","size":0,"file_type":"FOLDER"},
		{"id":11,"parent_id":10,"name":"Arrival.2016.2160p.UHD.BluRay.REMUX.HEVC-GRP.mkv","size":45000000000,"file_type":"VIDEO"}
	],"cursor":"page-2"}`)}, nil
	}
	if string(r.Body) != "cursor=page-2&per_page=1000" || r.Method != "POST" {
		return plugins.FetchResponse{Status: 400, Body: []byte(`{}`)}, nil
	}
	return plugins.FetchResponse{Status: 200, Body: []byte(`{"files":[
		{"id":20,"parent_id":0,"name":"Severance","size":0,"file_type":"FOLDER"},
		{"id":21,"parent_id":20,"name":"Season 1","size":0,"file_type":"FOLDER"},
		{"id":22,"parent_id":21,"name":"S01E02.mkv","size":2000000000,"file_type":"VIDEO"}
	],"cursor":null}`)}, nil
}

// The put.io example runs its sync, catalogue, stream and open routes inside
// the real hosted runtime.
func TestPutioHostedSyncAndOpen(t *testing.T) {
	pkg, err := kit.LoadDir("putio")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kit.Pack(pkg)
	if err != nil {
		t.Fatal(err)
	}
	packed, err := kit.LoadPkgBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if report := kit.Check(context.Background(), packed); !report.OK {
		t.Fatalf("install conformance: %+v", report.Errors)
	}
	h := &putioHost{fixtureHost: fixtureHost{kv: map[string][]byte{}}, secrets: map[string]string{"token": "oauth-secret"}}
	engine := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer engine.Close()
	rt, err := plugins.HostedRuntimeFactory(engine)(plugins.Installed{ID: packed.Manifest.ID, Manifest: packed.Manifest, Host: h, Files: func(p string) ([]byte, bool) { v, ok := packed.Files[p]; return v, ok }})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	call := func(method, path string) string {
		t.Helper()
		r, e := rt.Call(context.Background(), plugins.Request{Method: method, Path: path, Body: json.RawMessage(`{}`)})
		if e != nil || r.Status != 200 {
			t.Fatalf("%s: %d %s %v", path, r.Status, r.Body, e)
		}
		return string(r.Body)
	}
	// Drive the sync job's continuation as Ether does.
	body := `{}`
	for steps := 0; ; steps++ {
		r, e := rt.Call(context.Background(), plugins.Request{Method: "POST", Path: "/ether/job/sync", Body: json.RawMessage(body)})
		if e != nil || r.Status != 200 || steps > 20 {
			t.Fatalf("sync step %d: %d %s %v", steps, r.Status, r.Body, e)
		}
		var step struct {
			Done         bool            `json:"done"`
			Continuation json.RawMessage `json:"continuation"`
		}
		if err := json.Unmarshal(r.Body, &step); err != nil {
			t.Fatal(err)
		}
		if step.Done {
			break
		}
		body = `{"continuation":` + string(step.Continuation) + `}`
	}
	if got := h.fetched[0]; got.Headers["Authorization"] != "Bearer oauth-secret" || !strings.Contains(got.URL, "parent_id=-1") {
		t.Fatalf("list request = %+v", got)
	}
	if got := call("GET", "/catalog/movie/putio-movies.json"); !strings.Contains(got, `"id":"tmdb:329865"`) {
		t.Fatalf("movies = %s", got)
	}
	if got := call("GET", "/stream/series/tmdb%3A95396%3A1%3A2.json"); !strings.Contains(got, `"id":"22"`) || !strings.Contains(got, `"lazy":true`) {
		t.Fatalf("episode = %s", got)
	}
	if got := call("GET", "/ether/open/11"); !strings.Contains(got, `"url":"https://api.put.io/v2/files/11/stream?oauth_token=dl-secret"`) {
		t.Fatalf("open = %s", got)
	}
	for k, v := range h.kv {
		if strings.Contains(string(v), "secret") {
			t.Fatalf("KV %s holds a token: %s", k, v)
		}
	}
}

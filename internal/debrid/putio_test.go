package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// fakePutio answers the put.io API the way the live service does: a held
// torrent completes on add ("simulated") into a folder of files, an unheld
// one stays DOWNLOADING.
type fakePutio struct {
	mu        sync.Mutex
	held      bool // put.io already holds the torrent
	adds      int
	cancelled []string
	deleted   []string
	dlReads   int
}

func (f *fakePutio) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":"ERROR","error_type":"invalid_grant","error_message":"Unauthorized"}`))
			return
		}
		_ = r.ParseForm()
		transfer := func(status string, fileID int) string {
			return `{"id":77,"hash":"` + testHash + `","status":"` + status + `","file_id":` + itoa(fileID) + `,"source":"magnet:?xt=urn:btih:` + strings.ToUpper(testHash) + `"}`
		}
		switch {
		case r.URL.Path == "/transfers/add":
			f.adds++
			if !strings.Contains(r.Form.Get("url"), testHash) {
				t.Errorf("add url %q", r.Form.Get("url"))
			}
			if f.held {
				_, _ = w.Write([]byte(`{"status":"OK","transfer":` + transfer("COMPLETED", 500) + `}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"OK","transfer":{"id":77,"status":"PREPARING_DOWNLOAD","file_id":null}}`))
		case r.URL.Path == "/transfers/77":
			if f.held {
				_, _ = w.Write([]byte(`{"status":"OK","transfer":` + transfer("SEEDING", 500) + `}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"OK","transfer":` + transfer("DOWNLOADING", 0) + `}`))
		case r.URL.Path == "/transfers/list":
			_, _ = w.Write([]byte(`{"status":"OK","transfers":[` + transfer("COMPLETED", 500) + `],"cursor":null}`))
		case r.URL.Path == "/transfers/cancel":
			f.cancelled = append(f.cancelled, r.Form.Get("transfer_ids"))
			_, _ = w.Write([]byte(`{"status":"OK"}`))
		case r.URL.Path == "/files/delete":
			t.Errorf("put.io files were deleted: %s", r.Form.Get("file_ids"))
			f.deleted = append(f.deleted, r.Form.Get("file_ids"))
			_, _ = w.Write([]byte(`{"status":"OK"}`))
		case r.URL.Path == "/files/500":
			_, _ = w.Write([]byte(`{"status":"OK","file":{"id":500,"name":"Show.S01","size":3000000000,"file_type":"FOLDER"}}`))
		case r.URL.Path == "/files/502":
			_, _ = w.Write([]byte(`{"status":"OK","file":{"id":502,"name":"Show.S01E02.1080p.mkv","size":1400000000,"file_type":"VIDEO"}}`))
		case r.URL.Path == "/files/list" && r.URL.Query().Get("parent_id") == "500":
			_, _ = w.Write([]byte(`{"status":"OK","files":[
				{"id":501,"name":"Show.S01E01.1080p.mkv","size":1300000000,"file_type":"VIDEO"},
				{"id":503,"name":"Extras","size":0,"file_type":"FOLDER"}],"cursor":"c2"}`))
		case r.URL.Path == "/files/list/continue" && r.Form.Get("cursor") == "c2":
			_, _ = w.Write([]byte(`{"status":"OK","files":[{"id":502,"name":"Show.S01E02.1080p.mkv","size":1400000000,"file_type":"VIDEO"}],"cursor":null}`))
		case r.URL.Path == "/files/list" && r.URL.Query().Get("parent_id") == "503":
			_, _ = w.Write([]byte(`{"status":"OK","files":[{"id":504,"name":"Featurette.mkv","size":90000000,"file_type":"VIDEO"}],"cursor":null}`))
		case r.URL.Path == "/account/info":
			if r.URL.Query().Get("download_token") == "1" {
				f.dlReads++
			}
			_, _ = w.Write([]byte(`{"status":"OK","info":{"username":"owner","account_active":true,"plan_expiration_date":"2099-01-01T00:00:00","download_token":"DLTOKEN"}}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"ERROR","error_type":"NOT_FOUND","error_message":"not found"}`))
		}
	})
}

func itoa(n int) string {
	if n == 0 {
		return "null"
	}
	b, _ := json.Marshal(n)
	return string(b)
}

func TestPutioHeldTorrentPlaysFromItsFolder(t *testing.T) {
	f := &fakePutio{held: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	p := newPutio(testKey, fastOpts(srv.URL))
	ctx := context.Background()
	if _, err := p.CheckCached(ctx, []string{testHash}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("checkcached: %v", err)
	}
	acq, err := p.Acquire(ctx, episodeReq(true))
	if err != nil {
		t.Fatal(err)
	}
	if acq.TorrentID != "77" || acq.File.ID != "502" || acq.File.Path != "Show.S01E02.1080p.mkv" || acq.File.Size != 1400000000 || !acq.Added {
		t.Fatalf("acquired %+v", acq)
	}
	dl, err := p.Link(ctx, Handle{TorrentID: "77", FileID: acq.File.ID, Size: acq.File.Size})
	if err != nil {
		t.Fatal(err)
	}
	if dl.URL != srv.URL+"/files/502/stream?oauth_token=DLTOKEN" || !dl.redirectable || dl.Expires.IsZero() || dl.Size != 1400000000 {
		t.Fatalf("link %+v", dl)
	}
	// The download token is read once, not per link.
	if _, err := p.Link(ctx, Handle{TorrentID: "77", FileID: "502"}); err != nil || f.dlReads != 1 {
		t.Fatalf("second link: %v, token reads %d", err, f.dlReads)
	}
	if id, err := newPutio(testKey, fastOpts(srv.URL)).Find(ctx, testHash); err != nil || id != "77" {
		t.Fatalf("find %q %v", id, err)
	}
	if len(f.cancelled) != 0 || len(f.deleted) != 0 {
		t.Fatalf("a held torrent was removed: %v %v", f.cancelled, f.deleted)
	}
}

func TestPutioUnheldTorrentIsCancelledNeverDeleted(t *testing.T) {
	f := &fakePutio{held: false}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	p := newPutio(testKey, fastOpts(srv.URL))
	ctx := context.Background()
	if _, err := p.Acquire(ctx, acquireReq(true)); !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("cached-only: %v", err)
	}
	if f.adds != 1 || len(f.cancelled) != 1 || f.cancelled[0] != "77" || len(f.deleted) != 0 {
		t.Fatalf("not-held transfer not cancelled, or files deleted: adds %d cancelled %v deleted %v", f.adds, f.cancelled, f.deleted)
	}
	// A held torrent that then fails file selection is left alone.
	f.held, f.cancelled = true, nil
	req := acquireReq(true)
	req.Choose = func([]File) (File, error) { return File{}, errNoVideo }
	if _, err := p.Acquire(ctx, req); err == nil || len(f.cancelled) != 0 || len(f.deleted) != 0 {
		t.Fatalf("held transfer touched: %v cancelled %v deleted %v", err, f.cancelled, f.deleted)
	}
	f.held = false
	// With downloads allowed the transfer stays and is followed.
	_, err := p.Acquire(ctx, acquireReq(false))
	if !errors.Is(err, core.ErrNotCached) || pendingTorrent(err) != "77" {
		t.Fatalf("download: %v pending %q", err, pendingTorrent(err))
	}
}

func TestPutioIsRedirectableAndRejectsABadToken(t *testing.T) {
	if !directKind(Payload{Kind: config.DebridPutio, Redirectable: true}) || directKind(Payload{Kind: config.DebridPutio}) {
		t.Fatal("put.io links are redirectable only when the provider marks them")
	}
	f := &fakePutio{held: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	p := newPutio("wrong", fastOpts(srv.URL))
	if _, err := p.Account(context.Background()); !errors.Is(err, ErrAuth) || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("bad token: %v", err)
	}
	a, err := newPutio(testKey, fastOpts(srv.URL)).Account(context.Background())
	if err != nil || a.User != "owner" || !a.Premium || a.Expires.Year() != 2099 {
		t.Fatalf("account %+v %v", a, err)
	}
}

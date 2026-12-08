package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestGuessPutioVideo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		folders []string
		want    putioGuess
		ok      bool
	}{
		{"Arrival.2016.2160p.UHD.BluRay.REMUX.HEVC-GRP.mkv", []string{"Arrival (2016)"}, putioGuess{media: "movie", title: "Arrival", year: 2016}, true},
		{"Charlottes.Web.2006.1080p.BluRay.mkv", nil, putioGuess{media: "movie", title: "Charlottes Web", year: 2006}, true},
		{"Severance.S01E02.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv", nil, putioGuess{media: "show", title: "Severance", season: 1, episode: 2}, true},
		{"S01E03.mkv", []string{"Severance", "Season 1"}, putioGuess{media: "show", title: "Severance", season: 1, episode: 3}, true},
		{"03 - Who Is Alive.mkv", []string{"Severance (2022)", "Season 1"}, putioGuess{media: "show", title: "Severance", year: 2022, season: 1, episode: 3}, true},
		{"E05.mkv", []string{"Lost", "Season 2"}, putioGuess{media: "show", title: "Lost", season: 2, episode: 5}, true},
		{"Episode 5.mkv", []string{"Lost", "Season 2"}, putioGuess{media: "show", title: "Lost", season: 2, episode: 5}, true},
		{"1x05.mkv", []string{"Breaking Bad"}, putioGuess{media: "show", title: "Breaking Bad", season: 1, episode: 5}, true},
		{"S01E02 The Casino.mkv", []string{"chill.institute", "Mythic Quest. Raven's Banquet Season 1"}, putioGuess{media: "show", title: "Mythic Quest Raven's Banquet", season: 1, episode: 2}, true},
		{"Lost (2004) - S01E05 - White Rabbit (1080p BluRay x265 Silence).mkv", nil, putioGuess{media: "show", title: "Lost", year: 2004, season: 1, episode: 5}, true},
		// Films whose titles start with or are numbers keep their titles.
		{"300.2006.1080p.mkv", nil, putioGuess{media: "movie", title: "300", year: 2006}, true},
		{"21 Jump Street 2012.mkv", nil, putioGuess{media: "movie", title: "21 Jump Street", year: 2012}, true},
		{"12 Angry Men (1957).mkv", nil, putioGuess{media: "movie", title: "12 Angry Men", year: 1957}, true},
		{"10.Cloverfield.Lane.2016.mkv", nil, putioGuess{media: "movie", title: "10 Cloverfield Lane", year: 2016}, true},
		{"30.Rock.S01E01.mkv", nil, putioGuess{media: "show", title: "30 Rock", season: 1, episode: 1}, true},
		// Names that say nothing about the title are left unmatched.
		{"S01E03.mkv", []string{"Downloads"}, putioGuess{}, false},
		{"Pilot.HDTV.x264.mkv", []string{"Lost", "Season 1"}, putioGuess{media: "movie", title: "Pilot"}, true},
	} {
		got, ok := guessPutioVideo(tc.name, tc.folders)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s in %v: got %+v %v, want %+v %v", tc.name, tc.folders, got, ok, tc.want, tc.ok)
		}
	}
}

// A put.io account becomes two file-backed sources: its synced library
// holds only the titles and episodes the account has files for, and a
// file plays from put.io as a debrid payload.
func TestPutioLibrarySyncAndPlay(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	released := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, title := range []core.Title{
		{Key: core.MovieKey(329865), Type: core.TypeMovie, IDs: core.IDs{TMDB: 329865}, Title: "Arrival", Year: 2016, Released: released},
		{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "Not On The Account", Year: 2001, Released: released},
		{Key: core.ShowKey(95396), Type: core.TypeShow, IDs: core.IDs{TMDB: 95396}, Title: "Severance", Year: 2022, Released: released},
	} {
		if err := cat.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer putio-oauth" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/files/list":
			lists.Add(1)
			_, _ = fmt.Fprint(w, `{"status":"OK","cursor":null,"files":[
				{"id":10,"parent_id":0,"name":"Arrival (2016)","file_type":"FOLDER","size":0},
				{"id":11,"parent_id":10,"name":"Arrival.2016.2160p.UHD.BluRay.REMUX.HEVC-GRP.mkv","file_type":"VIDEO","size":45000000000},
				{"id":12,"parent_id":10,"name":"Arrival.2016.Sample.mkv","file_type":"VIDEO","size":50000000},
				{"id":13,"parent_id":10,"name":"Featurettes","file_type":"FOLDER","size":0},
				{"id":14,"parent_id":13,"name":"Making Of.mkv","file_type":"VIDEO","size":900000000},
				{"id":20,"parent_id":0,"name":"Severance","file_type":"FOLDER","size":0},
				{"id":21,"parent_id":20,"name":"Season 1","file_type":"FOLDER","size":0},
				{"id":22,"parent_id":21,"name":"Severance.S01E02.1080p.WEB-DL.mkv","file_type":"VIDEO","size":2000000000},
				{"id":23,"parent_id":21,"name":"S01E03.mkv","file_type":"VIDEO","size":2100000000},
				{"id":30,"parent_id":0,"name":"Unknown home video.mp4","file_type":"VIDEO","size":300000000}]}`)
		case "/files/11":
			_, _ = fmt.Fprint(w, `{"status":"OK","file":{"id":11,"name":"Arrival.2016.2160p.UHD.BluRay.REMUX.HEVC-GRP.mkv","size":45000000000,"file_type":"VIDEO"}}`)
		case "/account/info":
			_, _ = fmt.Fprint(w, `{"status":"OK","info":{"username":"home","download_token":"putio-download"}}`)
		default:
			t.Errorf("unexpected put.io request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	deb := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "home", Name: "Home", Kind: config.DebridPutio, APIKey: "putio-oauth", Enabled: true}}},
		debrid.Options{DB: db, ProviderOptions: debrid.ProviderOptions{BaseURL: srv.URL}})
	a := &App{cfg: cfg, db: db, catalog: cat, collections: cols, libraries: libs, debrid: deb}
	a.wireCatalogueSources()
	t.Cleanup(a.Close)
	libAPI := (&librariesConsole{app: a}).handler()
	create := func(media string) core.Library {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"name": "put.io " + media, "mediaType": media, "sources": []string{"putio:home:" + media}})
		w := httptest.NewRecorder()
		libAPI.ServeHTTP(w, httptest.NewRequest("POST", "/", strings.NewReader(string(raw))))
		var lib core.Library
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &lib) != nil {
			t.Fatalf("create %s library: %d %s", media, w.Code, w.Body)
		}
		return lib
	}
	movies, shows := create("movie"), create("show")
	a.refreshDueCatalogueSources(ctx)
	members := func(lib core.Library) []core.RatingKey {
		rows, err := db.QueryContext(ctx, `SELECT key FROM libraries_catalogue_members WHERE source_id=? ORDER BY key`, lib.Sources[0])
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []core.RatingKey
		for rows.Next() {
			var k int64
			_ = rows.Scan(&k)
			out = append(out, core.RatingKey(k))
		}
		return out
	}
	if got := members(movies); len(got) != 1 || got[0] != core.MovieKey(329865) {
		t.Fatalf("movie members %v", got)
	}
	if got := members(shows); len(got) != 1 || got[0] != core.ShowKey(95396) {
		t.Fatalf("show members %v", got)
	}
	if lists.Load() != 2 {
		t.Fatalf("listings: %d", lists.Load())
	}
	// Only the episodes on the account are listed under the show.
	show, err := cat.Get(ctx, core.ShowKey(95396))
	if err != nil {
		t.Fatal(err)
	}
	if !cat.ArrLibraryDownloaded(ctx, core.MovieKey(329865)) || cat.ArrLibraryDownloaded(ctx, core.MovieKey(1)) {
		t.Fatal("file-backed membership is wrong")
	}
	_ = show
	var data string
	if err := db.QueryRowContext(ctx, `SELECT data FROM arr_titles WHERE source_id=?`, shows.Sources[0]).Scan(&data); err != nil {
		t.Fatal(err)
	}
	var item putioItem
	if err := json.Unmarshal([]byte(data), &item); err != nil || item.Statistics.EpisodeFileCount != 2 || len(item.EpisodePaths) != 2 {
		t.Fatalf("show state %s", data)
	}

	// Play: the movie's file becomes a put.io payload Ether relays; its link
	// carries the account-wide download token, so it is never redirectable.
	rels := a.fileSourceReleases(ctx, core.SearchRequest{Type: core.TypeMovie, ArrTitleKey: core.MovieKey(329865), Title: "Arrival", Year: 2016})
	if len(rels) != 1 || !strings.HasPrefix(rels[0].GUID, "putio-file:") || rels[0].Size != 45000000000 {
		t.Fatalf("releases %+v", rels)
	}
	eps := a.fileSourceReleases(ctx, core.SearchRequest{Type: core.TypeEpisode, ArrTitleKey: core.ShowKey(95396), Title: "Severance", Season: 1, Episode: 3})
	if len(eps) != 1 || !strings.Contains(eps[0].GUID, ":23") {
		t.Fatalf("episode releases %+v", eps)
	}
	raw, err := a.prepareFileSourceRelease(ctx, rels[0])
	if err != nil {
		t.Fatal(err)
	}
	p, err := debrid.DecodePayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != config.DebridPutio || p.FileID != "11" || p.URL != srv.URL+"/files/11/stream?oauth_token=putio-download" || p.Redirectable || p.InfoHash != "" {
		t.Fatalf("payload %+v", p)
	}
	// A forged release for a file the account does not list is refused.
	forged := rels[0]
	forged.GUID = strings.Replace(forged.GUID, ":11", ":999", 1)
	if _, err := a.prepareFileSourceRelease(ctx, forged); err == nil {
		t.Fatal("forged put.io file opened")
	}
}

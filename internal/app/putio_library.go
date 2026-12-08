package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// A put.io account configured under Sources › Debrid is also two catalogue
// sources, "putio:<provider id>:movie" and "putio:<provider id>:show": the
// titles the account has video files for. A library built on one shows
// only those titles and, for shows, only the seasons and episodes it has
// files for. Its state lives in arr_titles in the same JSON shape a
// Radarr or Sonarr connection writes (hasFile, statistics, etherEpisodePaths),
// so the file-backed library code serves both. Play opens the put.io file
// itself through the debrid engine; nothing is downloaded or transcoded.

type putioSourceRef struct {
	account debrid.PutioAccount
	media   string // "movie" or "show"
}

func putioSourceID(account, media string) string {
	return core.PutioCatalogueSourcePrefix + account + ":" + media
}

// putioSource resolves a source id to its configured, enabled account.
func (a *App) putioSource(id string) (putioSourceRef, bool) {
	rest, ok := strings.CutPrefix(id, core.PutioCatalogueSourcePrefix)
	if !ok || a.debrid == nil {
		return putioSourceRef{}, false
	}
	i := strings.LastIndexByte(rest, ':')
	if i <= 0 {
		return putioSourceRef{}, false
	}
	account, media := rest[:i], rest[i+1:]
	if media != "movie" && media != "show" {
		return putioSourceRef{}, false
	}
	acc, ok := a.debrid.PutioAccount(account)
	return putioSourceRef{account: acc, media: media}, ok
}

func (a *App) putioCatalogueSources() []catalogueSource {
	if a.debrid == nil {
		return nil
	}
	var out []catalogueSource
	for _, acc := range a.debrid.PutioAccounts() {
		for _, media := range []string{"movie", "show"} {
			name := "put.io — " + acc.Name + " movies"
			if media == "show" {
				name = "put.io — " + acc.Name + " shows"
			}
			out = append(out, catalogueSource{ID: putioSourceID(acc.ID, media), IntegrationID: acc.ID, Name: name, Owner: "put.io",
				Group: "putio", MediaTypes: []string{media}, Enabled: true, Health: "unknown", Libraries: []catalogueLibrary{}})
		}
	}
	return out
}

// putioEntry is one matched video: the put.io file and where it plays.
type putioEntry struct {
	FileID  int64  `json:"fileId"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Season  int    `json:"season,omitempty"`
	Episode int    `json:"episode,omitempty"`
}

// putioItem is the arr_titles row of one title. hasFile, statistics and
// etherEpisodePaths are what the file-backed library SQL reads.
type putioItem struct {
	HasFile    bool `json:"hasFile"`
	Statistics struct {
		EpisodeFileCount int `json:"episodeFileCount"`
	} `json:"statistics"`
	EpisodePaths []collections.ArrEpisodePath `json:"etherEpisodePaths,omitempty"`
	Files        []putioEntry                 `json:"putioFiles"`
}

var (
	putioVideo     = regexp.MustCompile(`(?i)\.(mkv|mp4|m4v|avi|mov|ts|m2ts|webm|wmv|mpg|mpeg)$`)
	putioSample    = regexp.MustCompile(`(?i)(^|[^a-z])(sample|trailer)([^a-z]|$)`)
	putioExtras    = regexp.MustCompile(`(?i)^(featurettes?|extras?|deleted scenes|behind the scenes|interviews?|shorts|bonus|trailers?|samples?|other)$`)
	putioSeasonDir = regexp.MustCompile(`(?i)^(?:season|series|staffel|saison)\s*(\d{1,2})\b|^s(\d{1,2})$`)
	// putioEpisodeOnly is a name that is only an episode marker, optionally
	// followed by an episode title: "S01E03", "E05", "Episode 5", "1x05",
	// "03 - Who Is Alive". A name that is a number and nothing else ("300",
	// "1917") is not: it may be a film's title.
	putioEpisodeOnly = regexp.MustCompile(`(?i)^(?:s(\d{1,2})\s*e(\d{1,3})(?:\s|$)|(\d{1,2})x(\d{2,3})(?:\s|$)|(?:e|ep|episode)\s*(\d{1,3})(?:\s|$)|(\d{1,3})\s+-\s)`)
	// putioGenericDir is a folder that names no title.
	putioGenericDir = regexp.MustCompile(`(?i)^(?:movies?|films?|tv|tv shows?|shows?|series|downloads?|videos?|media|complete|chill\.institute|items shared with you)$`)
)

// putioGuess is what a video's name and folders say it is.
type putioGuess struct {
	media   string // "movie" or "show"
	title   string
	year    int
	season  int
	episode int
}

// guessPutioVideo reads a video's own name and, when that is only an
// episode marker ("S01E03.mkv", "03 - Who Is Alive.mkv"), its folders,
// innermost first. ok is false for a video it cannot name.
func guessPutioVideo(name string, folders []string) (putioGuess, bool) {
	base := strings.TrimSpace(strings.TrimSuffix(name, path.Ext(name)))
	info := releaseparse.Parse(base)
	g := putioGuess{media: "movie", title: info.Title, year: info.Year}
	if len(info.Seasons) == 1 && len(info.Episodes) > 0 {
		g.media, g.season, g.episode = "show", info.Seasons[0], info.Episodes[0]
	}
	// An episode-only name carries no show title of its own.
	if m := putioEpisodeOnly.FindStringSubmatch(strings.ReplaceAll(base, ".", " ")); m != nil {
		g = putioGuess{media: "show"}
		switch {
		case m[2] != "":
			g.season, _ = strconv.Atoi(m[1])
			g.episode, _ = strconv.Atoi(m[2])
		case m[4] != "":
			g.season, _ = strconv.Atoi(m[3])
			g.episode, _ = strconv.Atoi(m[4])
		case m[5] != "":
			g.episode, _ = strconv.Atoi(m[5])
		default:
			g.episode, _ = strconv.Atoi(m[6])
		}
	}
	if g.title != "" {
		return g, g.media == "movie" || g.season > 0
	}
	for i := len(folders) - 1; i >= 0; i-- {
		dir := strings.TrimSpace(folders[i])
		if s := putioSeasonDir.FindStringSubmatch(dir); s != nil {
			if g.season == 0 {
				g.season, _ = strconv.Atoi(s[1] + s[2])
			}
			continue
		}
		up := releaseparse.Parse(dir)
		if up.Title == "" || putioGenericDir.MatchString(up.Title) || putioGenericDir.MatchString(dir) {
			return putioGuess{}, false
		}
		if g.media != "show" || g.episode == 0 {
			return putioGuess{}, false
		}
		if g.season == 0 && len(up.Seasons) == 1 {
			g.season = up.Seasons[0]
		}
		if g.season == 0 {
			return putioGuess{}, false
		}
		return putioGuess{media: "show", title: up.Title, year: up.Year, season: g.season, episode: g.episode}, true
	}
	return putioGuess{}, false
}

// putioListing is one account walk: folders by id and the videos.
type putioListing struct {
	folders map[int64]debrid.PutioFile
	videos  []debrid.PutioFile
}

func (l putioListing) folderNames(parent int64) []string {
	var names []string
	for depth := 0; parent > 0 && depth < 16; depth++ {
		f, ok := l.folders[parent]
		if !ok {
			break
		}
		names = append([]string{f.Name}, names...)
		parent = f.ParentID
	}
	return names
}

func readPutioListing(ctx context.Context, acc debrid.PutioAccount) (putioListing, error) {
	l := putioListing{folders: map[int64]debrid.PutioFile{}}
	err := acc.ListFiles(ctx, func(page []debrid.PutioFile) error {
		for _, f := range page {
			switch {
			case f.Folder:
				l.folders[f.ID] = f
			case putioVideo.MatchString(f.Name) && !putioSample.MatchString(f.Name):
				l.videos = append(l.videos, f)
			}
		}
		return ctx.Err()
	})
	return l, err
}

// syncPutioCatalogue reads the account, matches its videos to catalogue
// titles and replaces the source's membership and file state.
func (a *App) syncPutioCatalogue(ctx context.Context, id string) error {
	src, ok := a.putioSource(id)
	if !ok {
		return errors.New("This put.io account is not configured under Sources › Debrid")
	}
	if a.collections == nil || a.catalog == nil {
		return errors.New("catalogue sources unavailable")
	}
	key := core.CatalogueSourceStorageKey(id)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_state(source_id,refreshed,item_count) VALUES(?,?,0)
		ON CONFLICT(source_id) DO UPDATE SET refreshed=excluded.refreshed,listed=0,last_error=''`, key, arrCatalogueSyncing); err != nil {
		return fmt.Errorf("%w: %w", errArrCatalogueSave, err)
	}
	listing, err := readPutioListing(ctx, src.account)
	if err != nil {
		return err
	}
	type video struct {
		file  debrid.PutioFile
		guess putioGuess
	}
	var videos []video
	refIndex := map[collections.NameRef]int{}
	var refs []collections.NameRef
	for _, f := range listing.videos {
		folders := listing.folderNames(f.ParentID)
		if slices.ContainsFunc(folders, func(n string) bool { return putioExtras.MatchString(strings.TrimSpace(n)) }) {
			continue
		}
		g, ok := guessPutioVideo(f.Name, folders)
		if !ok || g.media != src.media {
			continue
		}
		ref := collections.NameRef{Type: g.media, Title: g.title, Year: g.year}
		if _, seen := refIndex[ref]; !seen {
			refIndex[ref] = len(refs)
			refs = append(refs, ref)
		}
		videos = append(videos, video{f, g})
	}
	keys, titles, pending := a.matchPutioNames(ctx, refs)
	if err := ctx.Err(); err != nil {
		return err
	}
	matched := map[core.RatingKey]core.Title{}
	for _, t := range titles {
		if string(t.Type) == src.media {
			matched[t.Key] = t
		}
	}
	items := map[core.RatingKey]*putioItem{}
	for _, v := range videos {
		k := keys[refIndex[collections.NameRef{Type: v.guess.media, Title: v.guess.title, Year: v.guess.year}]]
		if _, ok := matched[k]; !ok {
			continue
		}
		it := items[k]
		if it == nil {
			it = &putioItem{}
			items[k] = it
		}
		e := putioEntry{FileID: v.file.ID, Name: v.file.Name, Size: v.file.Size, Season: v.guess.season, Episode: v.guess.episode}
		it.Files = append(it.Files, e)
		if src.media == "movie" {
			it.HasFile = true
			continue
		}
		if e.Season > 0 && e.Episode > 0 && !slices.ContainsFunc(it.EpisodePaths, func(p collections.ArrEpisodePath) bool { return p.Season == e.Season && p.Episode == e.Episode }) {
			it.EpisodePaths = append(it.EpisodePaths, collections.ArrEpisodePath{Season: e.Season, Episode: e.Episode, Path: strconv.FormatInt(e.FileID, 10)})
			it.Statistics.EpisodeFileCount++
		}
	}
	var members []core.Title
	for k, it := range items {
		if src.media == "show" && it.Statistics.EpisodeFileCount == 0 {
			continue
		}
		members = append(members, matched[k])
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := a.catalog.UpsertCollectionTitles(writeCtx, members); err != nil {
		return fmt.Errorf("%w: %w", errArrCatalogueSave, err)
	}
	tx, err := a.db.BeginTx(writeCtx, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", errArrCatalogueSave, err)
	}
	defer tx.Rollback()
	if err := replaceCatalogueMembers(writeCtx, tx, key, members); err != nil {
		return fmt.Errorf("%w: %w", errArrCatalogueSave, err)
	}
	if _, err := tx.ExecContext(writeCtx, `DELETE FROM arr_titles WHERE source_id=?`, key); err != nil {
		return fmt.Errorf("%w: %w", errArrCatalogueSave, err)
	}
	rows := make([][]any, 0, len(members))
	for _, t := range members {
		data, err := json.Marshal(items[t.Key])
		if err != nil {
			return err
		}
		// arr_id is unique per source: the title key's low bits are.
		rows = append(rows, []any{key, int64(t.Key), int64(t.Key), "putio", string(data)})
	}
	for batch := range slices.Chunk(rows, 200) {
		if err := insertArrBatch(writeCtx, tx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES `, ``, batch); err != nil {
			return fmt.Errorf("%w: %w", errArrCatalogueSave, err)
		}
	}
	lastError := ""
	if pending > 0 {
		lastError = fmt.Sprintf("%d titles are still being matched; they appear after the next refresh", pending)
	}
	if _, err := tx.ExecContext(writeCtx, `UPDATE libraries_catalogue_state SET refreshed=?,item_count=?,listed=?,last_error=? WHERE source_id=?`,
		time.Now().Unix(), len(members), len(videos), lastError, key); err != nil {
		return fmt.Errorf("%w: %w", errArrCatalogueSave, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: %w", errArrCatalogueSave, err)
	}
	a.catalog.CatalogueSourcesChanged()
	return nil
}

// putioItemFor reads the stored files of a title in one put.io source.
func (a *App) putioItemFor(ctx context.Context, source string, key core.RatingKey) (putioItem, bool) {
	var data string
	if err := a.db.QueryRowContext(ctx, `SELECT data FROM arr_titles WHERE source_id=? AND key=? LIMIT 1`, core.CatalogueSourceStorageKey(source), int64(key)).Scan(&data); err != nil {
		return putioItem{}, false
	}
	var it putioItem
	return it, json.Unmarshal([]byte(data), &it) == nil
}

func putioFileGUID(source string, key core.RatingKey, e putioEntry) string {
	return fmt.Sprintf("putio-file:%s:%s:%d:%d:%d", source, key, e.Season, e.Episode, e.FileID)
}

// putioReleases offers the put.io files of the requested title from every
// put.io source a library uses, as direct releases opened at Play.
func (a *App) putioReleases(ctx context.Context, req core.SearchRequest) []core.Release {
	if req.ArrTitleKey == 0 || req.ReleaseAliasesOnly || core.IsBackgroundCheck(ctx) || core.SpeculativeIndexerWork(ctx) || a.debrid == nil {
		return nil
	}
	media := "movie"
	if req.Type == core.TypeEpisode || req.Type == core.TypeSeason {
		media = "show"
	}
	var out []core.Release
	for _, acc := range a.debrid.PutioAccounts() {
		source := putioSourceID(acc.ID, media)
		it, ok := a.putioItemFor(ctx, source, req.ArrTitleKey)
		if !ok {
			continue
		}
		for _, e := range it.Files {
			if media == "show" && (e.Season != req.Season || e.Episode != req.Episode) {
				continue
			}
			name := strings.TrimSuffix(e.Name, path.Ext(e.Name))
			info := releaseparse.Parse(name)
			info.Title, info.Year = req.Title, req.Year
			category := 2000
			if media == "show" {
				info.Seasons, info.Episodes, info.AirDate = []int{req.Season}, []int{req.Episode}, ""
				category = 5000
			}
			guid := putioFileGUID(source, req.ArrTitleKey, e)
			out = append(out, core.Release{ID: fmt.Sprintf("putio:%x", sha256.Sum256([]byte(guid))), GUID: guid,
				Name: name, Indexer: "put.io — " + acc.Name, Protocol: "direct", Size: e.Size, Info: info, Category: category,
				TitleIDs: req.IDs, TitleIDsEchoed: true, PubDate: time.Now(), Grabs: 1_000_000})
		}
	}
	return out
}

// preparePutioFile builds the playable payload of a release putioReleases
// offered, after checking the file is still in the source's stored state.
func (a *App) preparePutioFile(ctx context.Context, rel core.Release) ([]byte, error) {
	rest, ok := strings.CutPrefix(rel.GUID, "putio-file:")
	if !ok || a.debrid == nil {
		return nil, core.ErrNotAvailable
	}
	fields := strings.Split(rest, ":")
	// putio:<account>:<media> may itself hold colons in the account id.
	if len(fields) < 7 {
		return nil, core.ErrNotAvailable
	}
	n := len(fields)
	source := strings.Join(fields[:n-4], ":")
	key, kerr := core.ParseRatingKey(fields[n-4])
	season, serr := strconv.Atoi(fields[n-3])
	episode, eerr := strconv.Atoi(fields[n-2])
	fileID, ferr := strconv.ParseInt(fields[n-1], 10, 64)
	if kerr != nil || serr != nil || eerr != nil || ferr != nil {
		return nil, core.ErrNotAvailable
	}
	src, ok := a.putioSource(source)
	if !ok {
		return nil, core.ErrSourceUnavailable
	}
	it, ok := a.putioItemFor(ctx, source, key)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	i := slices.IndexFunc(it.Files, func(e putioEntry) bool {
		return e.FileID == fileID && e.Season == season && e.Episode == episode
	})
	if i < 0 {
		return nil, core.ErrNotAvailable
	}
	e := it.Files[i]
	var target *core.ReleaseTarget
	if season > 0 {
		target = &core.ReleaseTarget{Season: season, Episode: episode}
	}
	return a.debrid.PutioFilePayload(ctx, src.account.ID, rel.ID, e.FileID, e.Name, e.Size, target)
}

// fileSourceReleases offers the files of the requested title that a Radarr
// or Sonarr connection or a put.io account holds.
func (a *App) fileSourceReleases(ctx context.Context, req core.SearchRequest) []core.Release {
	return append(a.arrLocalReleases(ctx, req), a.putioReleases(ctx, req)...)
}

// prepareFileSourceRelease opens a release fileSourceReleases offered.
func (a *App) prepareFileSourceRelease(ctx context.Context, rel core.Release) ([]byte, error) {
	if strings.HasPrefix(rel.GUID, "putio-file:") {
		return a.preparePutioFile(ctx, rel)
	}
	return a.prepareArrFile(ctx, rel)
}

// matchPutioNames resolves file names to catalogue titles. The local title
// index (built from TMDB's public daily export, so it needs no API key)
// answers first: one title of that kind and normalized name, with the year
// when the name has one; among several, the search's best. Names it cannot
// place go to the TMDB lookup list sources use, when a key is configured.
func (a *App) matchPutioNames(ctx context.Context, refs []collections.NameRef) ([]core.RatingKey, []core.Title, int) {
	keys := make([]core.RatingKey, len(refs))
	byKey := map[core.RatingKey]core.Title{}
	var rest []collections.NameRef
	var restAt []int
	for i, r := range refs {
		if t, ok := a.matchPutioLocal(ctx, r); ok {
			keys[i], byKey[t.Key] = t.Key, t
			continue
		}
		rest, restAt = append(rest, r), append(restAt, i)
	}
	pending := 0
	if len(rest) > 0 && a.collections != nil {
		more, titles, p := a.collections.ResolveNames(ctx, rest)
		pending = p
		for j, k := range more {
			keys[restAt[j]] = k
		}
		for _, t := range titles {
			byKey[t.Key] = t
		}
	}
	titles := make([]core.Title, 0, len(byKey))
	for _, t := range byKey {
		titles = append(titles, t)
	}
	return keys, titles, pending
}

func (a *App) matchPutioLocal(ctx context.Context, r collections.NameRef) (core.Title, bool) {
	typ := core.TypeMovie
	if r.Type == "show" {
		typ = core.TypeShow
	}
	found, err := a.catalog.SearchAll(ctx, r.Title, []core.MediaType{typ}, 20)
	if err != nil {
		return core.Title{}, false
	}
	want := putioNorm(r.Title)
	var same []core.Title
	for _, t := range found {
		if t.Type == typ && t.IDs.TMDB > 0 && (putioNorm(t.Title) == want || putioNorm(t.OriginalTitle) == want) {
			same = append(same, t)
		}
	}
	if len(same) == 0 && typ == core.TypeShow {
		// A show renamed after its first seasons keeps its old, longer name
		// in release names ("Mythic Quest Raven's Banquet").
		for _, t := range found {
			if t.Type == typ && t.IDs.TMDB > 0 && strings.HasPrefix(want, putioNorm(t.Title)+" ") {
				same = append(same, t)
			}
		}
		if len(same) > 1 {
			return core.Title{}, false
		}
	}
	if len(same) == 0 {
		return core.Title{}, false
	}
	if r.Year > 0 {
		for _, t := range same {
			year := t.Year
			if year == 0 {
				// Index titles carry no year until their details are read.
				if full, err := a.catalog.Get(ctx, t.Key); err == nil && full != nil {
					t, year = *full, full.Year
				}
			}
			if year == r.Year || (typ == core.TypeShow && year > 0 && year >= r.Year-1 && year <= r.Year+1) {
				return t, true
			}
		}
		return core.Title{}, false
	}
	if len(same) == 1 || typ == core.TypeShow {
		return same[0], true
	}
	return core.Title{}, false
}

func putioNorm(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(strings.ReplaceAll(s, "&", " and ")) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
			continue
		}
		space = true
	}
	return strings.TrimPrefix(b.String(), "the ")
}

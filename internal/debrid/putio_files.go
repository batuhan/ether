package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A put.io account is also a library: the files the owner keeps there
// play as titles (internal/app/putio_library.go). Those files have no
// torrent to re-add, so their payloads carry the put.io file id and no
// info hash, and a fresh link always comes from the same account.

// PutioFile is one file in a put.io account listing.
type PutioFile struct {
	ID       int64
	ParentID int64
	Name     string
	Size     int64
	Folder   bool
}

// PutioAccount is a configured, enabled put.io provider.
type PutioAccount struct {
	ID   string // config.DebridProvider.ID
	Name string
	p    *putio
}

// PutioAccounts lists the enabled put.io providers.
func (s *Service) PutioAccounts() []PutioAccount {
	var out []PutioAccount
	for _, e := range s.active() {
		if p, ok := e.p.(*putio); ok && e.config().Kind == config.DebridPutio {
			out = append(out, PutioAccount{ID: e.config().ID, Name: displayName(e.config()), p: p})
		}
	}
	return out
}

// PutioAccount returns the enabled put.io provider with this id.
func (s *Service) PutioAccount(id string) (PutioAccount, bool) {
	for _, a := range s.PutioAccounts() {
		if a.ID == id {
			return a, true
		}
	}
	return PutioAccount{}, false
}

// ListFiles walks the whole account in one cursor walk (parent_id=-1),
// folders and videos only, calling page for every page so a caller can
// stop early or bound memory.
func (a PutioAccount) ListFiles(ctx context.Context, page func([]PutioFile) error) error {
	var cursor string
	for pages := 0; ; pages++ {
		if pages > 10000 {
			return errors.New("putio: listing did not end")
		}
		r := apiRequest{method: http.MethodGet, path: "/files/list", query: url.Values{"parent_id": {"-1"}, "per_page": {"1000"}, "file_type": {"FOLDER,VIDEO"}}}
		if cursor != "" {
			r = apiRequest{method: http.MethodPost, path: "/files/list/continue", form: url.Values{"cursor": {cursor}, "per_page": {"1000"}}}
		}
		data, err := a.p.do(ctx, r)
		if err != nil {
			return err
		}
		var out struct {
			Files []struct {
				ID       int64  `json:"id"`
				ParentID *int64 `json:"parent_id"`
				Name     string `json:"name"`
				Size     int64  `json:"size"`
				FileType string `json:"file_type"`
			} `json:"files"`
			Cursor string `json:"cursor"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			return errors.New("putio: unexpected file list")
		}
		files := make([]PutioFile, 0, len(out.Files))
		for _, f := range out.Files {
			var parent int64
			if f.ParentID != nil {
				parent = *f.ParentID
			}
			files = append(files, PutioFile{ID: f.ID, ParentID: parent, Name: f.Name, Size: f.Size, Folder: f.FileType == "FOLDER"})
		}
		if err := page(files); err != nil {
			return err
		}
		if out.Cursor == "" {
			return nil
		}
		cursor = out.Cursor
	}
}

// PutioFilePayload is the playable payload of a file in a put.io account.
// releaseID keys the segment cache; target names the title it plays as.
func (s *Service) PutioFilePayload(ctx context.Context, accountID, releaseID string, fileID int64, name string, size int64, target *core.ReleaseTarget) ([]byte, error) {
	e := s.entryByID(accountID)
	if e == nil || e.config().Kind != config.DebridPutio {
		return nil, fmt.Errorf("putio: account %q is not configured: %w", accountID, core.ErrSourceUnavailable)
	}
	p := Payload{Key: "putio:" + accountID + ":" + strconv.FormatInt(fileID, 10), ReleaseID: releaseID, Provider: accountID, Kind: config.DebridPutio,
		FileID: strconv.FormatInt(fileID, 10), Path: name, Size: size, Target: target, Release: name}
	if stored, ok := s.storedPayload(ctx, p.Key); ok && s.fresh(stored) && stored.FileID == p.FileID {
		stored.ReleaseID, stored.Target = releaseID, target
		return stored.Encode(), nil
	}
	out, err := s.relink(ctx, e, p)
	if err != nil {
		return nil, err
	}
	return out.Encode(), nil
}

// putioFile reports a payload for a file in a put.io account: it has a
// put.io file id and no torrent behind it.
func (p Payload) putioFile() bool {
	return p.Kind == config.DebridPutio && p.InfoHash == "" && p.FileID != "" && p.Provider != ""
}

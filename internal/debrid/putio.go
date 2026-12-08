package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// put.io API v2 (https://api.put.io/v2/docs, machine-readable at
// https://api.swaggerhub.com/apis/putio/putio). The owner's OAuth token is
// sent as a Bearer token. Successful answers are {"status":"OK", ...};
// errors are {"status":"ERROR","error_type":...,"error_message":...} with
// an HTTP 4xx/5xx status.
//
// put.io has no availability check. Adding a magnet whose torrent put.io
// already holds completes at once ("simulated": true) and gives the file or
// folder id; an unheld one starts a real download (DOWNLOADING), which a
// cached-only add cancels again. Checked against the live API.
//
// Endpoints used:
//
//	POST /transfers/add            form url=magnet          -> transfer{id,status,file_id,hash}
//	GET  /transfers/{id}                                    -> transfer{status,file_id,hash,error_message}
//	GET  /transfers/list?per_page=1000 (+ /continue cursor) -> transfers[{id,hash,status,file_id}] (reuse by hash)
//	POST /transfers/cancel         form transfer_ids=id    (unfinished transfers only; files are never deleted)
//	GET  /files/{id}                                        -> file{id,name,size,file_type}
//	GET  /files/list?parent_id=id&per_page=1000             -> files[...] + cursor (folder of a multi-file torrent)
//	GET  /account/info?download_token=1                     -> info{username, plan_expiration_date, download_token}
//
// Media is read from /files/{id}/stream?oauth_token=<download token>. The
// download token is put.io's media-only credential (the API accepts it only
// on media endpoints); the OAuth token never leaves Ether. That URL
// redirects to a put.io CDN host that serves byte ranges, and players follow
// that redirect themselves, so the link is redirectable: with Media delivery
// on Auto or Redirect a player reads put.io directly. put.io's CDN accepts
// only URLs carrying the download token, which opens every file in the
// account; an owner who shares Ether with people who should not hold it
// sets Media delivery to Relay.
const (
	putioBase    = "https://api.put.io/v2"
	putioLinkTTL = 6 * time.Hour
	// putioMaxFiles bounds a torrent folder walk (pages of 1,000).
	putioMaxFiles = 5000
)

type putio struct {
	pace   *accountPacer
	key    string
	opts   ProviderOptions
	list   listCache
	dlMu   sync.Mutex
	dl     string // the account's download token, read once
	dlAt   time.Time
	filesM sync.Mutex
	files  map[string][]File // transfer id -> files, for Link without a re-walk
}

func newPutio(key string, opts ProviderOptions) *putio {
	return &putio{pace: opts.paces.forAccount("putio", key, opts.Now), key: key, opts: opts.withDefaults(putioBase), files: map[string][]File{}}
}

func (p *putio) accountPace() *accountPacer { return p.pace }

func (p *putio) Kind() string { return "putio" }

type putioError struct {
	Status  string `json:"status"`
	Type    string `json:"error_type"`
	Message string `json:"error_message"`
}

type putioTransfer struct {
	ID           int64  `json:"id"`
	Hash         string `json:"hash"`
	Status       string `json:"status"`
	FileID       int64  `json:"file_id"`
	Source       string `json:"source"`
	ErrorMessage string `json:"error_message"`
}

type putioFile struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	FileType string `json:"file_type"`
}

func (p *putio) do(ctx context.Context, r apiRequest) ([]byte, error) {
	return pacedCall(ctx, p.pace, r, r.path == "/transfers/add", func(ctx context.Context, r apiRequest) ([]byte, error) {
		return p.request(ctx, r)
	})
}

func (p *putio) request(ctx context.Context, r apiRequest) ([]byte, error) {
	status, body, err := call(ctx, p.opts.HTTPClient, p.opts.BaseURL, r, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+p.key)
	})
	if err != nil {
		if status != 0 {
			logProviderHTTPError(ctx, p.key, status, body)
		}
		return nil, err
	}
	var e putioError
	_ = json.Unmarshal(body, &e)
	if status >= 200 && status < 300 && e.Status != "ERROR" {
		return body, nil
	}
	logProviderResponse(ctx, p.key, status, e.Type, e.Message)
	err = putioClassify(status, putioError{Type: cleanDiagnostic(e.Type, p.key), Message: cleanDiagnostic(e.Message, p.key)})
	if errors.Is(err, ErrAuth) {
		p.forgetDownloadToken()
	}
	return nil, err
}

// forgetDownloadToken drops the cached download token so the next link
// reads the account's current one (put.io rotates it on a password change).
func (p *putio) forgetDownloadToken() {
	p.dlMu.Lock()
	p.dl = ""
	p.dlMu.Unlock()
}

// putioClassify maps put.io's error types; the rest follow the HTTP status.
func putioClassify(status int, e putioError) error {
	msg := e.Message
	if msg == "" {
		msg = e.Type
	}
	switch e.Type {
	case "invalid_grant", "invalid_token", "invalid_scope", "Unauthorized", "PAYMENT_REQUIRED", "ACCOUNT_SUSPENDED":
		return fmt.Errorf("putio: %s: %w", msg, ErrAuth)
	case "TRANSFER_NOT_FOUND", "NOT_FOUND", "FILE_NOT_FOUND":
		return fmt.Errorf("putio: %s: %w", msg, ErrGone)
	case "NOT_ENOUGH_SPACE", "TOO_MANY_TRANSFERS", "QUEUE_FULL":
		return fmt.Errorf("putio: %s: %w", msg, ErrDownloadLimit)
	case "IS_MAGNET", "NOT_TORRENT", "INVALID_URL", "EMPTY_URL":
		return fmt.Errorf("putio: %s: %w", msg, core.ErrReleaseRejected)
	}
	if status == http.StatusPaymentRequired {
		return fmt.Errorf("putio: %s: %w", msg, ErrAuth)
	}
	if status >= 200 && status < 300 {
		status = http.StatusBadGateway
	}
	return statusError("putio", status, msg)
}

// CheckCached is unsupported: put.io has no availability check. A Play adds
// the magnet and takes it only when put.io completes it at once.
func (p *putio) CheckCached(context.Context, []string) (map[string]bool, error) {
	return nil, ErrUnsupported
}

// Find looks the hash up among the account's completed transfers.
func (p *putio) Find(ctx context.Context, hash string) (string, error) {
	return p.list.findShared(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *putio) findBackground(ctx context.Context, hash string) string {
	return p.list.background(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *putio) loadList(ctx context.Context) (map[string]string, error) {
	m := map[string]string{}
	var cursor string
	for pages := 0; pages < 20; pages++ {
		r := apiRequest{method: http.MethodGet, path: "/transfers/list", query: url.Values{"per_page": {"1000"}}}
		if cursor != "" {
			r = apiRequest{method: http.MethodPost, path: "/transfers/list/continue", form: url.Values{"cursor": {cursor}, "per_page": {"1000"}}}
		}
		data, err := p.do(ctx, r)
		if err != nil {
			return nil, err
		}
		var out struct {
			Transfers []putioTransfer `json:"transfers"`
			Cursor    string          `json:"cursor"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, errors.New("putio: unexpected transfer list")
		}
		for _, t := range out.Transfers {
			if putioDone(t) && t.FileID > 0 {
				if h := putioHash(t); h != "" {
					m[h] = strconv.FormatInt(t.ID, 10)
				}
			}
		}
		if out.Cursor == "" {
			break
		}
		cursor = out.Cursor
	}
	return m, nil
}

// putioHash is a transfer's info hash, from its hash field or its magnet.
func putioHash(t putioTransfer) string {
	if h := normalizeBareHash(t.Hash); h != "" {
		return h
	}
	if m := reMagnetHash.FindStringSubmatch(t.Source); m != nil {
		return strings.ToLower(m[1])
	}
	return ""
}

// putioDone: the transfer's files are on the account. SEEDING and
// PREPARING_SEED follow COMPLETED for torrents put.io keeps seeding.
func putioDone(t putioTransfer) bool {
	switch t.Status {
	case "COMPLETED", "SEEDING", "PREPARING_SEED":
		return true
	}
	return false
}

func (p *putio) transfer(ctx context.Context, id string) (putioTransfer, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/transfers/" + url.PathEscape(id)})
	if err != nil {
		return putioTransfer{}, err
	}
	var out struct {
		Transfer putioTransfer `json:"transfer"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.Transfer.ID == 0 {
		return putioTransfer{}, errors.New("putio: unexpected transfer")
	}
	return out.Transfer, nil
}

// transferFiles lists a completed transfer's files: the file itself for a
// single-file torrent, or every file under its folder, with paths relative
// to the torrent.
func (p *putio) transferFiles(ctx context.Context, root int64) ([]File, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/files/" + strconv.FormatInt(root, 10)})
	if err != nil {
		return nil, err
	}
	var top struct {
		File putioFile `json:"file"`
	}
	if err := json.Unmarshal(data, &top); err != nil || top.File.ID == 0 {
		return nil, errors.New("putio: unexpected file")
	}
	if top.File.FileType != "FOLDER" {
		return []File{{ID: strconv.FormatInt(top.File.ID, 10), Path: top.File.Name, Size: top.File.Size}}, nil
	}
	var out []File
	type dir struct {
		id     int64
		prefix string
	}
	queue := []dir{{top.File.ID, ""}}
	for len(queue) > 0 && len(out) < putioMaxFiles {
		d := queue[0]
		queue = queue[1:]
		var cursor string
		for len(out) < putioMaxFiles {
			r := apiRequest{method: http.MethodGet, path: "/files/list", query: url.Values{"parent_id": {strconv.FormatInt(d.id, 10)}, "per_page": {"1000"}}}
			if cursor != "" {
				r = apiRequest{method: http.MethodPost, path: "/files/list/continue", form: url.Values{"cursor": {cursor}, "per_page": {"1000"}}}
			}
			data, err := p.do(ctx, r)
			if err != nil {
				return nil, err
			}
			var page struct {
				Files  []putioFile `json:"files"`
				Cursor string      `json:"cursor"`
			}
			if err := json.Unmarshal(data, &page); err != nil {
				return nil, errors.New("putio: unexpected file list")
			}
			for _, f := range page.Files {
				name := path.Join(d.prefix, f.Name)
				if f.FileType == "FOLDER" {
					queue = append(queue, dir{f.ID, name})
					continue
				}
				out = append(out, File{ID: strconv.FormatInt(f.ID, 10), Path: name, Size: f.Size})
			}
			if page.Cursor == "" {
				break
			}
			cursor = page.Cursor
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("putio: transfer folder is empty: %w", ErrGone)
	}
	return out, nil
}

func (p *putio) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	return p.pace.acquireRemembered(ctx, req, p.opts.Now, p.acquire)
}

func (p *putio) acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	if req.Private && !req.privateChecked {
		var perr error
		req, perr = prepareAcquire(ctx, p, req, false)
		if perr != nil {
			return nil, perr
		}
	}
	id, added := req.TorrentID, false
	var t putioTransfer
	if id == "" {
		data, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/transfers/add", form: url.Values{"url": {req.Magnet}}})
		if err != nil {
			return nil, err
		}
		var out struct {
			Transfer putioTransfer `json:"transfer"`
		}
		if err := json.Unmarshal(data, &out); err != nil || out.Transfer.ID == 0 {
			return nil, errors.New("putio: add returned no transfer id")
		}
		t, id, added = out.Transfer, strconv.FormatInt(out.Transfer.ID, 10), true
	}
	cleanup := func() bool {
		if added && req.RemoveUncached {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if req.mayRemove(rctx, id) {
				return p.Remove(rctx, id) == nil
			}
		}
		return false
	}
	for polls := 0; !(putioDone(t) && t.FileID > 0) && polls < p.opts.ReadyPolls; polls++ {
		if polls > 0 || t.ID == 0 || !added {
			var err error
			if t, err = p.transfer(ctx, id); err != nil {
				return nil, err
			}
		}
		if putioDone(t) && t.FileID > 0 {
			break
		}
		if t.Status == "ERROR" {
			logProviderResponse(ctx, p.key, http.StatusOK, t.Status, t.ErrorMessage)
			cleanup()
			return nil, fmt.Errorf("putio: transfer failed: %w", core.ErrNotCached)
		}
		if err := sleep(ctx, p.opts.PollInterval); err != nil {
			return nil, err
		}
	}
	if !(putioDone(t) && t.FileID > 0) {
		err := fmt.Errorf("putio: torrent is not on put.io yet: %w", core.ErrNotCached)
		if req.CachedOnly && cleanup() {
			return nil, err
		}
		return nil, pending(id, err)
	}
	files, err := p.transferFiles(ctx, t.FileID)
	if err != nil {
		return nil, err
	}
	chosen, err := req.Choose(files)
	if err != nil {
		cleanup()
		return nil, err
	}
	p.filesM.Lock()
	p.files[id] = files
	p.filesM.Unlock()
	p.list.remember(req.InfoHash, id)
	return &Acquired{TorrentID: id, File: chosen, Added: added}, nil
}

// downloadToken returns the account's media-only download token, read once
// an hour so a rotated token (put.io rotates it on a password change) is
// picked up.
func (p *putio) downloadToken(ctx context.Context) (string, error) {
	p.dlMu.Lock()
	if p.dl != "" && p.opts.Now().Sub(p.dlAt) < time.Hour {
		dl := p.dl
		p.dlMu.Unlock()
		return dl, nil
	}
	p.dlMu.Unlock()
	info, err := p.accountInfo(ctx, true)
	if err != nil {
		return "", err
	}
	if info.DownloadToken == "" {
		return "", errors.New("putio: the account has no download token")
	}
	p.dlMu.Lock()
	p.dl, p.dlAt = info.DownloadToken, p.opts.Now()
	p.dlMu.Unlock()
	return info.DownloadToken, nil
}

// StreamURL is the media URL of a put.io file: put.io's stream endpoint
// with the account's download token. Players follow its redirect to the
// put.io CDN, which serves byte ranges.
func (p *putio) StreamURL(ctx context.Context, fileID string) (string, error) {
	if _, err := strconv.ParseInt(fileID, 10, 64); err != nil {
		return "", ErrGone
	}
	dl, err := p.downloadToken(ctx)
	if err != nil {
		return "", err
	}
	return p.opts.BaseURL + "/files/" + url.PathEscape(fileID) + "/stream?oauth_token=" + url.QueryEscape(dl), nil
}

func (p *putio) Link(ctx context.Context, h Handle) (DirectLink, error) {
	if h.FileID == "" {
		return DirectLink{}, ErrGone
	}
	// The file must still exist: a deleted transfer leaves a dead link.
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/files/" + url.PathEscape(h.FileID)})
	if err != nil {
		return DirectLink{}, err
	}
	var f struct {
		File putioFile `json:"file"`
	}
	if err := json.Unmarshal(data, &f); err != nil || f.File.ID == 0 {
		return DirectLink{}, errFileMissing
	}
	u, err := p.StreamURL(ctx, h.FileID)
	if err != nil {
		return DirectLink{}, err
	}
	size := f.File.Size
	if size <= 0 {
		size = h.Size
	}
	return DirectLink{URL: u, Size: size, Expires: p.opts.Now().Add(putioLinkTTL), redirectable: true}, nil
}

// Remove cancels a transfer Ether added that put.io has not finished. It
// never deletes files: a finished transfer's files may be ones the owner
// already had (put.io completes a held torrent at once into a folder), and
// a put.io account is the owner's own storage.
func (p *putio) Remove(ctx context.Context, torrentID string) error {
	if torrentID == "" {
		return nil
	}
	p.list.forget(torrentID)
	p.filesM.Lock()
	delete(p.files, torrentID)
	p.filesM.Unlock()
	t, err := p.transfer(ctx, torrentID)
	if errors.Is(err, ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if putioDone(t) {
		return nil
	}
	_, err = p.do(ctx, apiRequest{method: http.MethodPost, path: "/transfers/cancel", form: url.Values{"transfer_ids": {torrentID}}})
	return err
}

type putioAccountInfo struct {
	Username       string `json:"username"`
	AccountActive  *bool  `json:"account_active"`
	PlanExpiration string `json:"plan_expiration_date"`
	DownloadToken  string `json:"download_token"`
}

func (p *putio) accountInfo(ctx context.Context, withToken bool) (putioAccountInfo, error) {
	r := apiRequest{method: http.MethodGet, path: "/account/info"}
	if withToken {
		r.query = url.Values{"download_token": {"1"}}
	}
	data, err := p.do(ctx, r)
	if err != nil {
		return putioAccountInfo{}, err
	}
	var out struct {
		Info putioAccountInfo `json:"info"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.Info.Username == "" {
		return putioAccountInfo{}, errors.New("putio: unexpected account response")
	}
	return out.Info, nil
}

func (p *putio) Account(ctx context.Context) (Account, error) {
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeTest)
	info, err := p.accountInfo(ctx, false)
	if err != nil {
		return Account{}, err
	}
	a := Account{User: info.Username, Premium: info.AccountActive == nil || *info.AccountActive}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", time.DateOnly} {
		if t, err := time.Parse(layout, info.PlanExpiration); err == nil {
			a.Expires = t
			if !t.After(p.opts.Now()) {
				a.Premium = false
			}
			break
		}
	}
	return a, nil
}

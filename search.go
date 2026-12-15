package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"sync/atomic"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const (
	searchMaxResults = 500
	searchBatchSize  = 25
)

// SearchResult is one entry streamed back on the "search:result" channel.
type SearchResult struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	IsDir bool   `json:"isDir"`
}

type searchRun struct {
	cancel context.CancelFunc
}

// SearchFiles walks the server tree under root looking for names containing
// query (case-insensitive). Results stream to the frontend in batches on
// "search:result" (searchID, []SearchResult, isFinalBatch), and "search:done"
// (searchID, canceled, hadError) closes the run. Unreadable directories are
// skipped rather than aborting the walk. Returns the searchID for
// CancelSearch.
func (a *App) SearchFiles(serverID, root, query string) (string, error) {
	s, err := a.session(serverID)
	if err != nil {
		return "", err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return "", errors.New("empty search query")
	}
	if root == "" {
		root = "/"
	}

	id := fmt.Sprintf("search-%d", atomic.AddInt64(&a.searchSeq, 1))
	ctx, cancel := context.WithCancel(context.Background())
	a.searchMu.Lock()
	a.searches[id] = &searchRun{cancel: cancel}
	a.searchMu.Unlock()

	go func() {
		defer func() {
			cancel()
			a.searchMu.Lock()
			delete(a.searches, id)
			a.searchMu.Unlock()
		}()

		count := 0
		batch := make([]SearchResult, 0, searchBatchSize)
		flush := func(final bool) {
			if len(batch) == 0 && !final {
				return
			}
			if a.ctx != nil {
				wailsruntime.EventsEmit(a.ctx, "search:result", id, batch, final)
			}
			batch = make([]SearchResult, 0, searchBatchSize)
		}

		errLimit := errors.New("search result limit reached")
		stopped := false
		walkErr := s.searchWalk(root, ctx, func(p string, info os.FileInfo) error {
			if strings.Contains(strings.ToLower(info.Name()), query) {
				count++
				batch = append(batch, SearchResult{
					Path:  p,
					Name:  info.Name(),
					Size:  info.Size(),
					IsDir: info.IsDir(),
				})
				if len(batch) >= searchBatchSize {
					flush(false)
				}
				if count >= searchMaxResults {
					stopped = true
					return errLimit
				}
			}
			return nil
		})
		flush(true)

		canceled := ctx.Err() != nil
		hadError := !stopped && !canceled && walkErr != nil && !errors.Is(walkErr, errLimit)
		if a.ctx != nil {
			wailsruntime.EventsEmit(a.ctx, "search:done", id, canceled, hadError)
		}
	}()

	return id, nil
}

// searchWalk descends the remote tree depth-first, calling fn for every
// entry. Directories that can't be read are skipped rather than aborting the
// walk; a non-nil error from fn (or ctx cancellation) stops it.
func (s *SFTPSession) searchWalk(dir string, ctx context.Context, fn func(p string, info os.FileInfo) error) error {
	entries, err := s.sftpClient.ReadDir(dir)
	if err != nil {
		return nil // unreadable directory — skip, not fatal
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p := path.Join(dir, e.Name())
		if err := fn(p, e); err != nil {
			return err
		}
		if e.IsDir() {
			if err := s.searchWalk(p, ctx, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) CancelSearch(searchID string) {
	a.searchMu.Lock()
	run := a.searches[searchID]
	a.searchMu.Unlock()
	if run != nil {
		run.cancel()
	}
}

// stopAllSearches cancels every running search; used on shutdown.
func (a *App) stopAllSearches() {
	a.searchMu.Lock()
	runs := a.searches
	a.searches = make(map[string]*searchRun)
	a.searchMu.Unlock()
	for _, r := range runs {
		r.cancel()
	}
}

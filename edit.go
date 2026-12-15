package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const editPollInterval = 1500 * time.Millisecond

// remoteEdit is one "download → edit locally → push back" session. The
// watcher polls the local file's mtime; on change it emits "edit:changed"
// (editID, fileName) and the frontend offers to upload.
type remoteEdit struct {
	id         string
	serverID   string
	remotePath string
	dir        string
	localPath  string
	baseline   time.Time
	stop       chan struct{}
	once       sync.Once
}

// EditFile downloads remotePath to a private temp dir, opens it in the
// system's default editor, and starts watching the local copy. Returns
// {editId, fileName} for the frontend to address UploadEdit/StopEdit later.
func (a *App) EditFile(serverID, remotePath string) (map[string]string, error) {
	var editID string
	err := a.withSession(serverID, func(s *SFTPSession) error {
		info, err := s.sftpClient.Stat(remotePath)
		if err != nil {
			return fmt.Errorf("failed to stat remote file: %w", err)
		}
		if info.IsDir() {
			return errors.New("cannot edit a directory")
		}

		name := path.Base(remotePath)
		dir, err := os.MkdirTemp("", "stexplorer-edit-")
		if err != nil {
			return err
		}
		localPath := filepath.Join(dir, name)

		if err := s.DownloadFile(remotePath, localPath, context.Background(), nil); err != nil {
			os.RemoveAll(dir)
			return fmt.Errorf("failed to download for editing: %w", err)
		}

		st, err := os.Stat(localPath)
		if err != nil {
			os.RemoveAll(dir)
			return err
		}

		editID = fmt.Sprintf("edit-%d", atomic.AddInt64(&a.editSeq, 1))
		e := &remoteEdit{
			id:         editID,
			serverID:   serverID,
			remotePath: remotePath,
			dir:        dir,
			localPath:  localPath,
			baseline:   st.ModTime(),
			stop:       make(chan struct{}),
		}

		if err := openLocalPath(localPath); err != nil {
			os.RemoveAll(dir)
			return fmt.Errorf("file downloaded but the editor failed to open: %w", err)
		}

		// Only start watching (and keep the temp copy) once the editor
		// actually opened — otherwise the session would leak.
		a.editMu.Lock()
		a.edits[editID] = e
		a.editMu.Unlock()
		go a.watchEdit(e)

		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"editId":     editID,
		"fileName":   path.Base(remotePath),
		"remotePath": remotePath,
	}, nil
}

// watchEdit polls the local file and emits edit:changed whenever its mtime
// moves past the last-seen baseline. Runs until StopEdit or shutdown.
func (a *App) watchEdit(e *remoteEdit) {
	ticker := time.NewTicker(editPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stop:
			return
		case <-ticker.C:
		}

		st, err := os.Stat(e.localPath)
		if err != nil {
			return // temp file deleted under us — stop watching
		}
		if !st.ModTime().After(e.baseline) {
			continue
		}
		e.baseline = st.ModTime()
		if a.ctx != nil {
			wailsruntime.EventsEmit(a.ctx, "edit:changed", e.id, path.Base(e.remotePath))
		}
	}
}

// UploadEdit pushes the local copy back to its original remote path.
func (a *App) UploadEdit(editID string) error {
	e := a.lookupEdit(editID)
	if e == nil {
		return fmt.Errorf("edit session not found: %s", editID)
	}
	info, err := os.Stat(e.localPath)
	if err != nil {
		return err
	}
	return a.withSession(e.serverID, func(s *SFTPSession) error {
		return a.tm.Submit("upload", path.Base(e.remotePath), info.Size(), func(id int64, ctx context.Context, tick func(read, total int64)) error {
			err := s.UploadFile(e.localPath, e.remotePath, ctx, tick)
			if err != nil && ctx.Err() == nil {
				// Don't leave a truncated file behind on failure.
				_ = s.sftpClient.Remove(e.remotePath)
			}
			return err
		})
	})
}

// StopEdit ends the editing session and removes the temp copy.
func (a *App) StopEdit(editID string) error {
	a.editMu.Lock()
	e := a.edits[editID]
	delete(a.edits, editID)
	a.editMu.Unlock()
	if e == nil {
		return nil
	}
	e.once.Do(func() { close(e.stop) })
	return os.RemoveAll(e.dir)
}

func (a *App) lookupEdit(editID string) *remoteEdit {
	a.editMu.Lock()
	defer a.editMu.Unlock()
	return a.edits[editID]
}

func (a *App) stopAllEdits() {
	a.editMu.Lock()
	edits := a.edits
	a.edits = make(map[string]*remoteEdit)
	a.editMu.Unlock()
	for _, e := range edits {
		e.once.Do(func() { close(e.stop) })
		os.RemoveAll(e.dir)
	}
}

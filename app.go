package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// keepaliveInterval probes the SSH connection so NAT/firewall state doesn't
// expire during idle periods.
const keepaliveInterval = 30 * time.Second

// App is the Wails-bound application struct.
type App struct {
	ctx           context.Context
	configManager *ConfigManager
	sessions      map[string]*SFTPSession
	sessionMu     sync.Mutex
	tm            *TransferManager

	// everConnected remembers which servers had at least one successful
	// connection in this run, so a dropped session can be re-dialed instead
	// of reporting "server not connected".
	everConnected map[string]bool

	// reconnectMu serializes re-dial attempts so concurrent failed
	// operations share one fresh session (see reconnectAfter).
	reconnectMu sync.Mutex

	// keepalive guards one probe loop per server (a reconnect replaces the
	// session; the old loop exits when it loses ownership).
	kaMu     sync.Mutex
	kaActive map[string]bool

	// dropTarget is the (serverID, remoteDir) that drag-and-drop will upload into.
	// The frontend updates it whenever it navigates.
	dropTargetMu     sync.Mutex
	dropTargetServer string
	dropTargetDir    string

	// Interactive SSH terminals, keyed by terminal ID.
	terminalsMu sync.Mutex
	terminals   map[string]*Terminal
	terminalSeq int64

	// Remote edit sessions (see edit.go).
	editMu  sync.Mutex
	edits   map[string]*remoteEdit
	editSeq int64
	// Recursive search runs (see search.go).
	searchMu  sync.Mutex
	searches  map[string]*searchRun
	searchSeq int64
}

func NewApp() *App {
	a := &App{
		configManager: NewConfigManager("servers.json"),
		sessions:      make(map[string]*SFTPSession),
		everConnected: make(map[string]bool),
		kaActive:      make(map[string]bool),
		edits:         make(map[string]*remoteEdit),
		searches:      make(map[string]*searchRun),
	}
	a.tm = NewTransferManager(a.emitTransferEvent)
	return a
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	wailsruntime.OnFileDrop(ctx, func(_, _ int, paths []string) {
		a.handleDrop(paths)
	})
}

// shutdown closes any open SFTP sessions and terminals when the app exits.
func (a *App) shutdown(ctx context.Context) {
	a.closeAllTerminals()
	a.stopAllEdits()
	a.stopAllSearches()
	a.tm.Shutdown()

	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	for id, s := range a.sessions {
		s.Close()
		delete(a.sessions, id)
	}
}

func (a *App) session(serverID string) (*SFTPSession, error) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	s, ok := a.sessions[serverID]
	if !ok {
		return nil, fmt.Errorf("server not connected: %s", serverID)
	}
	return s, nil
}

// ---------- Reconnect & keepalive ----------

// withSession runs op against the server's session. If the connection turns
// out to be dead (or is gone but this server connected earlier in the run),
// it re-dials once and retries the operation — the user keeps working after
// a network blip without manually reconnecting.
func (a *App) withSession(serverID string, op func(s *SFTPSession) error) error {
	s, err := a.session(serverID)
	if err != nil {
		a.sessionMu.Lock()
		known := a.everConnected[serverID]
		a.sessionMu.Unlock()
		if known {
			if s, rerr := a.reconnectAfter(serverID, nil); rerr == nil {
				return op(s)
			} else {
				return fmt.Errorf("connection lost and reconnect failed: %w", rerr)
			}
		}
		return err
	}

	err = op(s)
	if err == nil || !(isConnectionDead(err) || errors.Is(err, errSafeModeRetry)) {
		return err
	}
	s2, rerr := a.reconnectAfter(serverID, s)
	if rerr != nil {
		return fmt.Errorf("%v (reconnect failed: %v)", err, rerr)
	}
	return op(s2)
}

// reconnect re-dials a server and swaps the stored session. Concurrent
// callers recover the fresh session instead of re-dialing.
func (a *App) reconnectAfter(serverID string, stale *SFTPSession) (*SFTPSession, error) {
	a.reconnectMu.Lock()
	defer a.reconnectMu.Unlock()

	if stale != nil {
		a.sessionMu.Lock()
		current := a.sessions[serverID]
		a.sessionMu.Unlock()
		if current != nil && current != stale {
			return current, nil // someone else already reconnected
		}
	}

	target, err := a.configManager.FindServer(serverID)
	if err != nil {
		return nil, err
	}
	decrypted := *target
	if decrypted.Password, err = DecryptSecret(decrypted.Password); err != nil {
		return nil, fmt.Errorf("failed to decrypt password: %w", err)
	}
	if decrypted.Passphrase, err = DecryptSecret(decrypted.Passphrase); err != nil {
		return nil, fmt.Errorf("failed to decrypt passphrase: %w", err)
	}

	fresh, err := ConnectSFTP(decrypted)
	if err != nil {
		return nil, err
	}

	a.sessionMu.Lock()
	if old, ok := a.sessions[serverID]; ok {
		old.Close()
	}
	a.sessions[serverID] = fresh
	a.sessionMu.Unlock()

	a.startKeepalive(serverID, fresh)
	return fresh, nil
}

// startKeepalive launches (at most) one probe loop per server. When a probe
// fails the frontend is told so it can reflect the state; the dead session
// stays in place and the next operation transparently reconnects.
func (a *App) startKeepalive(serverID string, s *SFTPSession) {
	a.kaMu.Lock()
	if a.kaActive[serverID] {
		a.kaMu.Unlock()
		return
	}
	a.kaActive[serverID] = true
	a.kaMu.Unlock()

	go func() {
		defer func() {
			a.kaMu.Lock()
			delete(a.kaActive, serverID)
			a.kaMu.Unlock()
		}()

		ticker := time.NewTicker(keepaliveInterval)
		defer ticker.Stop()
		for range ticker.C {
			a.sessionMu.Lock()
			current, alive := a.sessions[serverID]
			owner := alive && current == s
			a.sessionMu.Unlock()
			if !owner {
				return // replaced by a newer session or removed
			}
			if _, _, err := s.sshClient.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				if a.ctx != nil {
					wailsruntime.EventsEmit(a.ctx, "server:disconnected", serverID)
				}
				return
			}
		}
	}()
}

// reconnectableSession returns a live session for interactive features
// (terminal), re-dialing first if the stored one is gone.
func (a *App) reconnectableSession(serverID string) (*SFTPSession, error) {
	s, err := a.session(serverID)
	if err == nil {
		return s, nil
	}
	a.sessionMu.Lock()
	known := a.everConnected[serverID]
	a.sessionMu.Unlock()
	if known {
		return a.reconnectAfter(serverID, nil)
	}
	return nil, err
}

// ---------- Server CRUD ----------

// GetServers returns the list of configured servers WITHOUT their secrets.
// The plaintext password / passphrase never leaves Go — the UI shows blank
// fields by default, and an empty value on save means "keep the current
// secret". HighThroughput is materialized so the UI always sees a definite
// bool (default true for legacy entries with no field).
func (a *App) GetServers() ([]ServerConfig, error) {
	configs, err := a.configManager.GetAllServers()
	if err != nil {
		return nil, err
	}
	for i := range configs {
		configs[i].Password = ""
		configs[i].Passphrase = ""
		if configs[i].HighThroughput == nil {
			f := false
			configs[i].HighThroughput = &f
		}
	}
	return configs, nil
}

// HasSecret reports whether the stored server has a saved password or
// passphrase. Used by the edit form to display the "(saved)" hint without
// ever sending the value to the frontend.
func (a *App) HasSecret(serverID string) (map[string]bool, error) {
	configs, err := a.configManager.GetAllServers()
	if err != nil {
		return nil, err
	}
	for _, c := range configs {
		if c.ID == serverID {
			return map[string]bool{
				"password":   c.Password != "",
				"passphrase": c.Passphrase != "",
			}, nil
		}
	}
	return map[string]bool{}, nil
}

// SaveServer inserts or updates a server. Empty ID creates a new entry.
func (a *App) SaveServer(s ServerConfig) (ServerConfig, error) {
	return a.configManager.Upsert(s)
}

// DeleteServer removes a server config and closes its open session if any.
func (a *App) DeleteServer(id string) error {
	a.sessionMu.Lock()
	if s, ok := a.sessions[id]; ok {
		s.Close()
		delete(a.sessions, id)
	}
	delete(a.everConnected, id)
	a.sessionMu.Unlock()
	return a.configManager.Delete(id)
}

// ---------- Connection ----------

func (a *App) ConnectToServer(serverID string) (string, error) {
	target, err := a.configManager.FindServer(serverID)
	if err != nil {
		return "", err
	}

	// Decrypt secrets right before they hit the SSH client. The plaintext
	// only exists in the local stack frame and dies with this call.
	decrypted := *target
	if decrypted.Password, err = DecryptSecret(decrypted.Password); err != nil {
		return "", fmt.Errorf("failed to decrypt password: %w", err)
	}
	if decrypted.Passphrase, err = DecryptSecret(decrypted.Passphrase); err != nil {
		return "", fmt.Errorf("failed to decrypt passphrase: %w", err)
	}

	session, err := ConnectSFTP(decrypted)
	if err != nil {
		return "", err
	}

	a.sessionMu.Lock()
	if old, ok := a.sessions[serverID]; ok {
		old.Close()
	}
	a.sessions[serverID] = session
	a.everConnected[serverID] = true
	a.sessionMu.Unlock()

	a.startKeepalive(serverID, session)

	pwd, err := session.sftpClient.Getwd()
	if err != nil {
		return "/", nil
	}
	return pwd, nil
}

// ---------- Browsing ----------

func (a *App) ListDirectory(serverID, dirPath string) ([]FileInfo, error) {
	var files []FileInfo
	err := a.withSession(serverID, func(s *SFTPSession) error {
		result, err := s.ListDir(dirPath)
		if err == nil {
			files = result
		}
		return err
	})
	return files, err
}

func (a *App) DeleteFile(serverID, p string) error {
	return a.DeleteFiles(serverID, []string{p})
}

// DeleteFiles removes a batch of paths, aggregating per-path failures so one
// bad entry doesn't hide what happened to the rest.
func (a *App) DeleteFiles(serverID string, paths []string) error {
	return a.withSession(serverID, func(s *SFTPSession) error {
		var failures []string
		for _, p := range paths {
			if err := s.Delete(p); err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", path.Base(p), err))
			}
		}
		if len(failures) > 0 {
			return errors.New(strings.Join(failures, "; "))
		}
		return nil
	})
}

func (a *App) RenameFile(serverID, oldPath, newPath string) error {
	return a.withSession(serverID, func(s *SFTPSession) error {
		return s.Rename(oldPath, newPath)
	})
}

func (a *App) MoveFile(serverID, oldPath, newPath string) error {
	return a.RenameFile(serverID, oldPath, newPath)
}

func (a *App) CreateDirectory(serverID, p string) error {
	return a.withSession(serverID, func(s *SFTPSession) error {
		return s.CreateDir(p)
	})
}

// GetDiskFree reports free/total bytes of the filesystem holding p. Returns
// an error on servers without the statvfs extension — the UI hides the
// indicator in that case.
func (a *App) GetDiskFree(serverID, p string) (map[string]int64, error) {
	var free, total int64
	err := a.withSession(serverID, func(s *SFTPSession) error {
		var err error
		free, total, err = s.StatVFS(p)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]int64{"free": free, "total": total}, nil
}

// ---------- Transfers ----------

func (a *App) emitTransferEvent(ev TransferEvent) {
	if a.ctx != nil {
		wailsruntime.EventsEmit(a.ctx, "transfer:progress", ev)
	}
}

func (a *App) CancelTransfer(id int64) {
	a.tm.Cancel(id)
}

func (a *App) DownloadFile(serverID, remotePath, fileName string) error {
	localPath, err := wailsruntime.SaveFileDialog(a.ctx, wailsruntime.SaveDialogOptions{
		DefaultFilename: fileName,
		Title:           "Save File",
	})
	if err != nil || localPath == "" {
		return err
	}

	return a.withSession(serverID, func(s *SFTPSession) error {
		return a.tm.Submit("download", fileName, 0, func(id int64, ctx context.Context, tick func(read, total int64)) error {
			err := s.DownloadFile(remotePath, localPath, ctx, tick)
			if err != nil {
				_ = os.Remove(localPath)
			}
			return err
		})
	})
}

// DownloadItems saves a batch of remote paths (files and/or directories,
// downloaded recursively) into one user-chosen local directory.
func (a *App) DownloadItems(serverID string, remotePaths []string) error {
	localDir, err := wailsruntime.OpenDirectoryDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "Choose download destination",
	})
	if err != nil || localDir == "" {
		return err
	}

	for _, rp := range remotePaths {
		target := rp
		err := a.withSession(serverID, func(s *SFTPSession) error {
			info, err := s.sftpClient.Stat(target)
			if err != nil {
				return err
			}
			name := path.Base(target)
			localPath := filepath.Join(localDir, name)

			if info.IsDir() {
				total, err := s.dirSize(target)
				if err != nil {
					return err
				}
				return a.tm.Submit("download", name+"/", total, func(id int64, ctx context.Context, _ func(read, total int64)) error {
					err := s.DownloadDir(target, localPath, ctx, a.tm.folderProgress(id, "download", name+"/", total))
					if err != nil {
						_ = os.RemoveAll(localPath)
					}
					return err
				})
			}

			return a.tm.Submit("download", name, info.Size(), func(id int64, ctx context.Context, tick func(read, total int64)) error {
				err := s.DownloadFile(target, localPath, ctx, tick)
				if err != nil {
					_ = os.Remove(localPath)
				}
				return err
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (a *App) UploadFile(serverID, remoteDir string) error {
	localPath, err := wailsruntime.OpenFileDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "Select file to upload",
	})
	if err != nil || localPath == "" {
		return err
	}

	return a.uploadEntries(serverID, remoteDir, []string{localPath})
}

// UploadFolder asks for a local directory and uploads it recursively.
func (a *App) UploadFolder(serverID, remoteDir string) error {
	localDir, err := wailsruntime.OpenDirectoryDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "Select folder to upload",
	})
	if err != nil || localDir == "" {
		return err
	}

	return a.uploadEntries(serverID, remoteDir, []string{localDir})
}

// PasteFromClipboard reads file paths from the system clipboard and uploads
// them to remoteDir. Returns the list of paths it consumed (so the UI can
// show a useful message). Currently Windows-only; other platforms return nil.
func (a *App) PasteFromClipboard(serverID, remoteDir string) ([]string, error) {
	paths, err := readClipboardFiles()
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	if err := a.uploadEntries(serverID, remoteDir, paths); err != nil {
		return nil, err
	}
	return paths, nil
}

// uploadEntries uploads local files and/or directories (drag-and-drop and
// dialogs land here). Each entry gets its own transfer record; folders are
// walked recursively with aggregated progress.
func (a *App) uploadEntries(serverID, remoteDir string, localPaths []string) error {
	for _, p := range localPaths {
		if err := a.withSession(serverID, func(s *SFTPSession) error {
			return a.uploadOne(s, serverID, p, remoteDir)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) uploadOne(s *SFTPSession, serverID, localPath, remoteDir string) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	name := filepath.Base(localPath)
	remotePath := path.Join(remoteDir, name)
	if remoteDir == "/" {
		remotePath = "/" + name
	}

	if info.IsDir() {
		total, err := walkLocalSize(localPath)
		if err != nil {
			return err
		}
		return a.tm.Submit("upload", name+"/", total, func(id int64, ctx context.Context, _ func(read, total int64)) error {
			err := s.UploadDir(localPath, remotePath, ctx, a.tm.folderProgress(id, "upload", name+"/", total))
			if err != nil {
				_ = s.sftpClient.Remove(remotePath)
			}
			return err
		})
	}

	return a.tm.Submit("upload", name, info.Size(), func(id int64, ctx context.Context, tick func(read, total int64)) error {
		err := s.uploadDelta(localPath, remotePath, ctx, nil, tick)
		err = a.maybeFallbackToSafeMode(serverID, err)
		if err != nil {
			_ = s.sftpClient.Remove(remotePath)
		}
		return err
	})
}

func (a *App) CopyFile(serverID, srcPath, dstPath string) error {
	return a.withSession(serverID, func(s *SFTPSession) error {
		info, err := s.sftpClient.Stat(srcPath)
		if err != nil {
			return err
		}
		name := path.Base(srcPath)
		return a.tm.Submit("copy", name, info.Size(), func(id int64, ctx context.Context, _ func(read, total int64)) error {
			err := s.CopyRemote(srcPath, dstPath, ctx, a.tm.folderProgress(id, "copy", name, info.Size()))
			if err != nil {
				_ = s.sftpClient.Remove(dstPath)
			}
			return err
		})
	})
}

// dirSize sums the byte size of every file under a remote directory.
func (s *SFTPSession) dirSize(p string) (int64, error) {
	var total int64
	entries, err := s.sftpClient.ReadDir(p)
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		if e.IsDir() {
			sub, err := s.dirSize(path.Join(p, e.Name()))
			if err != nil {
				return 0, err
			}
			total += sub
		} else {
			total += e.Size()
		}
	}
	return total, nil
}

// walkLocalSize sums the byte size of every file under a local directory.
func walkLocalSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total, err
}

// isConnectionDead matches error strings that pkg/sftp / net surface when
// the server kills the SSH connection mid-transfer (often because we pushed
// a packet bigger than the server tolerates). It's a heuristic; false
// positives are tolerable since we only flip a per-server flag.
func isConnectionDead(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false // cancel is not a dead connection
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	s := err.Error()
	for _, marker := range []string{
		"EOF",
		"broken pipe",
		"connection reset",
		"use of closed network connection",
		"connection lost",
		"unexpected packet",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// errSafeModeRetry marks the error returned when a transfer made the server
// drop the connection because of large packets and the per-server flag was
// flipped to safe mode. withSession treats it as retryable: the reconnect
// lands on safe limits and the operation runs again.
var errSafeModeRetry = errors.New("switched to safe mode")

// maybeFallbackToSafeMode inspects an error from a transfer operation. If
// the connection died AND the server is currently in high-throughput mode,
// flip the flag to false (persisted), close the dead session so the next
// op forces a reconnect at safe limits, and tell the frontend so it can
// surface a clear message.
func (a *App) maybeFallbackToSafeMode(serverID string, opErr error) error {
	if !isConnectionDead(opErr) {
		return opErr
	}

	target, _ := a.configManager.FindServer(serverID)
	if target == nil || !target.UseHighThroughput() {
		return opErr
	}

	_ = a.configManager.SetHighThroughput(serverID, false)

	a.sessionMu.Lock()
	if s, ok := a.sessions[serverID]; ok {
		s.Close()
		delete(a.sessions, serverID)
	}
	a.sessionMu.Unlock()

	if a.ctx != nil {
		wailsruntime.EventsEmit(a.ctx, "server:highThroughputDisabled", serverID)
	}

	return fmt.Errorf("%w: the server doesn't support large SFTP packets; reconnecting with safe limits and retrying", errSafeModeRetry)
}

// ---------- Open ----------

func (a *App) OpenFile(serverID, remotePath, fileName string) error {
	return a.withSession(serverID, func(s *SFTPSession) error {
		localPath := filepath.Join(os.TempDir(), fileName)
		return a.tm.Submit("download", fileName, 0, func(id int64, ctx context.Context, tick func(read, total int64)) error {
			if err := s.DownloadFile(remotePath, localPath, ctx, tick); err != nil {
				return fmt.Errorf("failed to download for opening: %w", err)
			}
			return openLocalPath(localPath)
		})
	})
}

func openLocalPath(p string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("cmd", "/c", "start", "", p).Start()
	case "darwin":
		return exec.Command("open", p).Start()
	default:
		return exec.Command("xdg-open", p).Start()
	}
}

// ---------- Drag and drop ----------

// SetDropTarget tells the backend which (server, dir) drag-drop should upload into.
func (a *App) SetDropTarget(serverID, dir string) {
	a.dropTargetMu.Lock()
	defer a.dropTargetMu.Unlock()
	a.dropTargetServer = serverID
	a.dropTargetDir = dir
}

func (a *App) handleDrop(paths []string) {
	a.dropTargetMu.Lock()
	srv := a.dropTargetServer
	dir := a.dropTargetDir
	a.dropTargetMu.Unlock()

	if srv == "" || len(paths) == 0 {
		return
	}

	go func() {
		err := a.uploadEntries(srv, dir, paths)
		if err != nil && a.ctx != nil {
			wailsruntime.EventsEmit(a.ctx, "drop:error", err.Error())
		} else if a.ctx != nil {
			wailsruntime.EventsEmit(a.ctx, "drop:done", dir)
		}
	}()
}

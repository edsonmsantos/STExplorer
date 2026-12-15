package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

type FileInfo struct {
	Name  string    `json:"name"`
	Size  int64     `json:"size"`
	IsDir bool      `json:"isDir"`
	Mode  string    `json:"mode"`
	Time  time.Time `json:"time"`
}

type SFTPSession struct {
	sshClient  *ssh.Client
	sftpClient *sftp.Client
}

func (s *SFTPSession) Close() {
	if s.sftpClient != nil {
		s.sftpClient.Close()
	}
	if s.sshClient != nil {
		s.sshClient.Close()
	}
}

// knownHostsPath returns the per-user known_hosts file, creating it if needed.
func knownHostsPath() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "Explorer")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	p := filepath.Join(dir, "known_hosts")
	if _, err := os.Stat(p); os.IsNotExist(err) {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return "", err
		}
		f.Close()
	}
	return p, nil
}

func tofuHostKeyCallback() (ssh.HostKeyCallback, error) {
	khPath, err := knownHostsPath()
	if err != nil {
		return nil, err
	}
	verify, err := knownhosts.New(khPath)
	if err != nil {
		return nil, err
	}

	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if err := verify(hostname, remote, key); err == nil {
			return nil
		} else {
			if kerr, ok := err.(*knownhosts.KeyError); ok && len(kerr.Want) == 0 {
				return appendKnownHost(khPath, hostname, remote, key)
			}
			return fmt.Errorf("host key verification failed for %s: %w", hostname, err)
		}
	}, nil
}

func appendKnownHost(path, hostname string, remote net.Addr, key ssh.PublicKey) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer f.Close()

	addrs := []string{knownhosts.Normalize(hostname)}
	if remote != nil {
		if ra := knownhosts.Normalize(remote.String()); ra != addrs[0] {
			addrs = append(addrs, ra)
		}
	}
	if _, err := f.WriteString(knownhosts.Line(addrs, key) + "\n"); err != nil {
		return err
	}
	return nil
}

func buildAuthMethods(config ServerConfig) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod

	if config.PrivateKeyPath != "" {
		// Users often paste paths with surrounding quotes or whitespace.
		pkPath := strings.Trim(strings.TrimSpace(config.PrivateKeyPath), `"'`)

		keyBytes, err := os.ReadFile(pkPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read private key %s: %w", pkPath, err)
		}

		signer, err := parsePrivateKey(keyBytes, config.Passphrase)
		if err != nil {
			return nil, fmt.Errorf("failed to parse private key at %s: %w", pkPath, err)
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}

	if config.Password != "" {
		methods = append(methods, ssh.Password(config.Password))
	}

	if len(methods) == 0 {
		// Try SSH agent (SSH_AUTH_SOCK)
		if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
			if conn, err := net.Dial("unix", sock); err == nil {
				agentClient := agent.NewClient(conn)
				if signers, err := agentClient.Signers(); err == nil && len(signers) > 0 {
					methods = append(methods, ssh.PublicKeys(signers...))
				}
			}
		}

		// Try standard default key files in ~/.ssh/
		if home, err := os.UserHomeDir(); err == nil {
			for _, name := range []string{"id_ed25519", "id_rsa", "id_ecdsa"} {
				keyPath := filepath.Join(home, ".ssh", name)
				if keyBytes, err := os.ReadFile(keyPath); err == nil {
					if signer, err := parsePrivateKey(keyBytes, ""); err == nil {
						methods = append(methods, ssh.PublicKeys(signer))
						break
					}
				}
			}
		}
	}

	if len(methods) == 0 {
		return nil, errors.New("no authentication method configured (provide password or privateKeyPath)")
	}
	return methods, nil
}

// parsePrivateKey is a wrapper around ssh.ParsePrivateKey that strips common
// noise (UTF-8/16 BOMs, leading whitespace) and turns the cryptic "no key
// found" error into something actionable when the user pointed at the wrong
// file or forgot the passphrase.
func parsePrivateKey(keyBytes []byte, passphrase string) (ssh.Signer, error) {
	// Strip BOMs.
	if bytes.HasPrefix(keyBytes, []byte{0xEF, 0xBB, 0xBF}) {
		keyBytes = keyBytes[3:]
	} else if bytes.HasPrefix(keyBytes, []byte{0xFF, 0xFE}) || bytes.HasPrefix(keyBytes, []byte{0xFE, 0xFF}) {
		return nil, errors.New("key file is UTF-16 encoded — re-save it as UTF-8 (PowerShell's default `>` redirect writes UTF-16)")
	}
	keyBytes = bytes.TrimLeft(keyBytes, " \t\r\n")

	if len(bytes.TrimSpace(keyBytes)) == 0 {
		return nil, errors.New("file is empty")
	}
	if bytes.HasPrefix(keyBytes, []byte("ssh-")) ||
		bytes.HasPrefix(keyBytes, []byte("ecdsa-")) ||
		bytes.HasPrefix(keyBytes, []byte("sk-")) {
		return nil, errors.New("this is a PUBLIC key (.pub) — point to the PRIVATE key file (usually the same name without .pub)")
	}
	if bytes.HasPrefix(keyBytes, []byte("PuTTY-User-Key-File-")) {
		return nil, errors.New("PuTTY .ppk format is not supported. In PuTTYgen open the .ppk and use Conversions → Export OpenSSH key, then point to the exported file")
	}
	if bytes.HasPrefix(keyBytes, []byte("---- BEGIN SSH2")) {
		return nil, errors.New("SSH2 (RFC 4716) format is not supported. Convert with: ssh-keygen -p -m PEM -f <your-key-file>")
	}
	if !bytes.Contains(keyBytes, []byte("-----BEGIN")) {
		return nil, errors.New("unsupported key format (no PEM '-----BEGIN' header found). Expected an OpenSSH/PEM private key")
	}

	if passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(passphrase))
	}

	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		var pmErr *ssh.PassphraseMissingError
		if errors.As(err, &pmErr) {
			return nil, errors.New("private key is encrypted — fill in the Passphrase field in the server settings")
		}
		return nil, err
	}
	return signer, nil
}

func ConnectSFTP(config ServerConfig) (*SFTPSession, error) {
	hostKeyCallback, err := tofuHostKeyCallback()
	if err != nil {
		return nil, fmt.Errorf("failed to init host key store: %w", err)
	}

	auth, err := buildAuthMethods(config)
	if err != nil {
		return nil, err
	}

	sshConfig := &ssh.ClientConfig{
		User:            config.User,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
		Timeout:         10 * time.Second,
	}

	addr := fmt.Sprintf("%s:%d", config.Host, config.Port)
	conn, err := ssh.Dial("tcp", addr, sshConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to dial ssh: %w", err)
	}

	// Throughput tuning. In high-throughput mode (default) we use 256 KB
	// packets and a wider concurrency window — modern OpenSSH-based servers
	// handle this fine and it's the difference between ~10 MB/s and saturating
	// the link on high-RTT routes. Some restricted SFTP services (e.g. Hetzner
	// Storage Box) drop the connection when sent >32 KB payloads; in that case
	// the upload error handler flips the server's HighThroughput flag to false
	// and the next reconnect lands in safe mode.
	opts := []sftp.ClientOption{
		sftp.UseConcurrentReads(true),
		sftp.UseConcurrentWrites(true),
	}
	if config.UseHighThroughput() {
		opts = append(opts,
			sftp.MaxPacketUnchecked(256*1024),
			sftp.MaxConcurrentRequestsPerFile(128),
		)
	}
	client, err := sftp.NewClient(conn, opts...)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to create sftp client: %w", err)
	}

	return &SFTPSession{
		sshClient:  conn,
		sftpClient: client,
	}, nil
}

func (s *SFTPSession) ListDir(p string) ([]FileInfo, error) {
	if p == "" {
		p = "."
	}
	files, err := s.sftpClient.ReadDir(p)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory '%s': %w", p, err)
	}

	result := make([]FileInfo, 0, len(files))
	for _, f := range files {
		result = append(result, FileInfo{
			Name:  f.Name(),
			Size:  f.Size(),
			IsDir: f.IsDir(),
			Mode:  f.Mode().String(),
			Time:  f.ModTime(),
		})
	}
	return result, nil
}

// StatVFS reports free/total bytes of the filesystem holding p. Requires the
// statvfs@openssh.com extension; errors on servers without it.
func (s *SFTPSession) StatVFS(p string) (free, total int64, err error) {
	vfs, err := s.sftpClient.StatVFS(p)
	if err != nil {
		return 0, 0, err
	}
	return int64(vfs.Bavail * vfs.Frsize), int64(vfs.Blocks * vfs.Frsize), nil
}

// progressReader wraps an io.Reader, aborts on context cancellation, and
// throttles onTick to ~12 emissions/second.
type progressReader struct {
	r        io.Reader
	ctx      context.Context
	read     int64
	total    int64
	onTick   func(read, total int64)
	lastEmit time.Time
}

func (p *progressReader) Read(buf []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.r.Read(buf)
	if n > 0 {
		atomic.AddInt64(&p.read, int64(n))
		now := time.Now()
		if now.Sub(p.lastEmit) > 80*time.Millisecond || err == io.EOF {
			p.lastEmit = now
			if p.onTick != nil {
				p.onTick(atomic.LoadInt64(&p.read), p.total)
			}
		}
	}
	return n, err
}

// deltaReader reports raw byte deltas (aggregation is the caller's job) and
// aborts on context cancellation.
type deltaReader struct {
	r       io.Reader
	ctx     context.Context
	onDelta func(n int64)
}

func (d *deltaReader) Read(buf []byte) (int, error) {
	if err := d.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := d.r.Read(buf)
	if n > 0 && d.onDelta != nil {
		d.onDelta(int64(n))
	}
	return n, err
}

func (s *SFTPSession) DownloadFile(remotePath, localPath string, ctx context.Context, onTick func(read, total int64)) error {
	srcFile, err := s.sftpClient.Open(remotePath)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	info, err := srcFile.Stat()
	if err != nil {
		return err
	}

	dstFile, err := os.Create(localPath)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	reader := &progressReader{r: srcFile, ctx: ctx, total: info.Size(), onTick: onTick}
	_, err = io.Copy(dstFile, reader)
	if err == nil {
		err = ctx.Err()
	}
	return err
}

func (s *SFTPSession) UploadFile(localPath, remotePath string, ctx context.Context, onTick func(read, total int64)) error {
	return s.uploadDelta(localPath, remotePath, ctx, nil, onTick)
}

func (s *SFTPSession) DownloadDir(remoteDir, localDir string, ctx context.Context, onDelta func(int64)) error {
	if err := os.MkdirAll(localDir, 0755); err != nil {
		return err
	}
	entries, err := s.sftpClient.ReadDir(remoteDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		rpath := path.Join(remoteDir, e.Name())
		lpath := filepath.Join(localDir, e.Name())
		if e.IsDir() {
			if err := s.DownloadDir(rpath, lpath, ctx, onDelta); err != nil {
				return err
			}
		} else if err := s.downloadDelta(rpath, lpath, ctx, onDelta); err != nil {
			return err
		}
	}
	return nil
}

func (s *SFTPSession) UploadDir(localDir, remoteDir string, ctx context.Context, onDelta func(int64)) error {
	var files []string
	var total int64
	err := filepath.WalkDir(localDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			files = append(files, p)
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		return err
	}

	if err := s.remoteMkdirAll(remoteDir); err != nil {
		return err
	}
	madeDirs := map[string]bool{path.Dir(remoteDir): true}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, rerr := filepath.Rel(localDir, f)
		if rerr != nil {
			return rerr
		}
		rpath := path.Join(remoteDir, filepath.ToSlash(rel))
		dir := path.Dir(rpath)
		if !madeDirs[dir] {
			if err := s.remoteMkdirAll(dir); err != nil {
				return err
			}
			madeDirs[dir] = true
		}
		if err := s.uploadDelta(f, rpath, ctx, onDelta, nil); err != nil {
			return err
		}
	}
	return nil
}

// remoteMkdirAll creates each path segment, tolerating segments that already
// exist (including races with the remote side).
func (s *SFTPSession) remoteMkdirAll(p string) error {
	p = path.Clean(p)
	if p == "/" || p == "." || p == "" {
		return nil
	}
	built := ""
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		built += "/" + seg
		if _, err := s.sftpClient.Stat(built); err == nil {
			continue
		}
		if err := s.sftpClient.Mkdir(built); err != nil {
			if _, serr := s.sftpClient.Stat(built); serr != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SFTPSession) uploadDelta(localPath, remotePath string, ctx context.Context, onDelta func(int64), onTick func(read, total int64)) error {
	srcFile, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	info, err := srcFile.Stat()
	if err != nil {
		return err
	}

	dstFile, err := s.sftpClient.Create(remotePath)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	var reader io.Reader
	if onDelta != nil {
		reader = &deltaReader{r: srcFile, ctx: ctx, onDelta: onDelta}
	} else {
		reader = &progressReader{r: srcFile, ctx: ctx, total: info.Size(), onTick: onTick}
	}
	_, err = io.Copy(dstFile, reader)
	if err == nil {
		err = ctx.Err()
	}
	return err
}

func (s *SFTPSession) downloadDelta(remotePath, localPath string, ctx context.Context, onDelta func(int64)) error {
	srcFile, err := s.sftpClient.Open(remotePath)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.Create(localPath)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	reader := &deltaReader{r: srcFile, ctx: ctx, onDelta: onDelta}
	_, err = io.Copy(dstFile, reader)
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// CopyRemote copies a file or directory tree inside the same SFTP server.
func (s *SFTPSession) CopyRemote(srcPath, dstPath string, ctx context.Context, onDelta func(int64)) error {
	info, err := s.sftpClient.Stat(srcPath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return s.copyTree(srcPath, dstPath, ctx, onDelta)
	}
	return s.copyOneFile(srcPath, dstPath, ctx, onDelta)
}

func (s *SFTPSession) copyOneFile(src, dst string, ctx context.Context, onDelta func(int64)) error {
	srcFile, err := s.sftpClient.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := s.sftpClient.Create(dst)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	reader := &deltaReader{r: srcFile, ctx: ctx, onDelta: onDelta}
	_, err = io.Copy(dstFile, reader)
	if err == nil {
		err = ctx.Err()
	}
	return err
}

func (s *SFTPSession) copyTree(src, dst string, ctx context.Context, onDelta func(int64)) error {
	if err := s.remoteMkdirAll(dst); err != nil {
		return err
	}
	entries, err := s.sftpClient.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		childSrc := path.Join(src, e.Name())
		childDst := path.Join(dst, e.Name())
		if e.IsDir() {
			if err := s.copyTree(childSrc, childDst, ctx, onDelta); err != nil {
				return err
			}
		} else if err := s.copyOneFile(childSrc, childDst, ctx, onDelta); err != nil {
			return err
		}
	}
	return nil
}

// Delete removes a file or, for directories, the entire tree. Missing paths
// are treated as success so retried batch deletes stay idempotent.
func (s *SFTPSession) Delete(p string) error {
	info, err := s.sftpClient.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.IsDir() {
		return s.deleteTree(p)
	}
	if err := s.sftpClient.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *SFTPSession) deleteTree(p string) error {
	entries, err := s.sftpClient.ReadDir(p)
	if err != nil {
		return err
	}
	for _, e := range entries {
		child := path.Join(p, e.Name())
		if e.IsDir() {
			if err := s.deleteTree(child); err != nil {
				return err
			}
		} else {
			if err := s.sftpClient.Remove(child); err != nil {
				return err
			}
		}
	}
	return s.sftpClient.RemoveDirectory(p)
}

func (s *SFTPSession) CreateDir(p string) error {
	return s.sftpClient.Mkdir(p)
}

// Rename prefers the posix-rename@openssh.com extension so moving onto an
// existing target works like it does locally; servers without the extension
// fall back to the spec rename (which refuses to overwrite).
func (s *SFTPSession) Rename(oldPath, newPath string) error {
	if err := s.sftpClient.PosixRename(oldPath, newPath); err == nil {
		return nil
	}
	return s.sftpClient.Rename(oldPath, newPath)
}

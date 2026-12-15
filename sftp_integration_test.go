package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// startTestSFTP spins an in-process SFTP server (pkg/sftp over an SSH
// transport on a loopback TCP socket) rooted at a temp dir, and returns a
// client session backed by the real code paths under test.
func startTestSFTP(t *testing.T) (*SFTPSession, string) {
	t.Helper()
	root := t.TempDir()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	serverConfig := &ssh.ServerConfig{NoClientAuth: true}
	serverConfig.AddHostKey(signer)

	// A real loopback socket — net.Pipe deadlocks the SSH version exchange
	// because neither side can write ahead of the other's read.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- func() error {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			sconn, chans, reqs, err := ssh.NewServerConn(conn, serverConfig)
			if err != nil {
				return err
			}
			defer sconn.Close()
			go ssh.DiscardRequests(reqs)
			for newCh := range chans {
				if newCh.ChannelType() != "session" {
					newCh.Reject(ssh.UnknownChannelType, "unsupported")
					continue
				}
				ch, chReqs, _ := newCh.Accept()
				go func() {
					served := false
					for req := range chReqs {
						if served || req.Type != "subsystem" || string(req.Payload[4:]) != "sftp" {
							req.Reply(false, nil)
							continue
						}
						req.Reply(true, nil)
						served = true
						// The classic server serves the real filesystem; tests
						// use absolute paths inside a temp dir.
						server, serr := sftp.NewServer(ch)
						if serr == nil {
							_ = server.Serve()
						}
					}
				}()
			}
			return nil
		}()
	}()

	clientConfig := &ssh.ClientConfig{
		User:            "test",
		Auth:            []ssh.AuthMethod{ssh.Password("")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	dial, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn, chans, reqs, err := ssh.NewClientConn(dial, listener.Addr().String(), clientConfig)
	if err != nil {
		t.Fatalf("ssh client handshake: %v", err)
	}
	client := ssh.NewClient(conn, chans, reqs)
	// Closing the SSH client tears down the socket, which unblocks the sftp
	// client's goroutines. (sftpClient.Close() alone can deadlock waiting for
	// the server to acknowledge the channel close.)
	t.Cleanup(func() { client.Close() })

	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		t.Fatalf("sftp client: %v", err)
	}

	return &SFTPSession{sshClient: client, sftpClient: sftpClient}, root
}

func makeLocalTree(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "alpha")
	write("sub/b.txt", "bravo")
	write("sub/deep/c.bin", "0123456789")
	return src
}

func TestIntegrationUploadDownloadDir(t *testing.T) {
	s, root := startTestSFTP(t)
	src := makeLocalTree(t)
	ctx := context.Background()

	// Upload the whole tree.
	if err := s.UploadDir(src, root+"/up", ctx, nil); err != nil {
		t.Fatalf("UploadDir: %v", err)
	}
	for _, p := range []string{"/up/a.txt", "/up/sub/b.txt", "/up/sub/deep/c.bin"} {
		if _, err := s.sftpClient.Stat(root + p); err != nil {
			t.Errorf("remote file missing after UploadDir: %s (%v)", p, err)
		}
	}

	// Download it back into another local dir and compare content.
	dst := t.TempDir()
	if err := s.DownloadDir(root+"/up", filepath.Join(dst, "up"), ctx, nil); err != nil {
		t.Fatalf("DownloadDir: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "up", "sub", "deep", "c.bin"))
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if string(got) != "0123456789" {
		t.Fatalf("content mismatch: %q", got)
	}
}

func TestIntegrationListSearchDeleteRename(t *testing.T) {
	s, root := startTestSFTP(t)
	ctx := context.Background()
	src := makeLocalTree(t)
	if err := s.UploadDir(src, root+"/proj", ctx, nil); err != nil {
		t.Fatalf("UploadDir: %v", err)
	}

	// ListDir sees the uploaded entries.
	files, err := s.ListDir(root + "/proj")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	if len(files) != 2 { // a.txt + sub
		t.Fatalf("expected 2 entries, got %d", len(files))
	}

	// searchWalk finds nested matches.
	var found []string
	err = s.searchWalk(root+"/proj", ctx, func(p string, info os.FileInfo) error {
		if info.Name() == "b.txt" {
			found = append(found, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("searchWalk: %v", err)
	}
	if len(found) != 1 || filepath.Base(found[0]) != "b.txt" {
		t.Fatalf("searchWalk result mismatch: %v", found)
	}

	// Rename works (with or without the posix-rename extension).
	if err := s.Rename(root+"/proj/a.txt", root+"/proj/renamed.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := s.sftpClient.Stat(root + "/proj/renamed.txt"); err != nil {
		t.Fatalf("renamed file missing: %v", err)
	}

	// Delete is idempotent (important for retried batch deletes).
	if err := s.Delete(root + "/proj/renamed.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := s.Delete(root + "/proj/renamed.txt"); err != nil {
		t.Fatalf("Delete of missing path should succeed: %v", err)
	}
}

func TestIntegrationCopyRemoteTree(t *testing.T) {
	s, root := startTestSFTP(t)
	ctx := context.Background()
	src := makeLocalTree(t)
	if err := s.UploadDir(src, root+"/orig", ctx, nil); err != nil {
		t.Fatalf("UploadDir: %v", err)
	}

	if err := s.CopyRemote(root+"/orig", root+"/copy", ctx, nil); err != nil {
		t.Fatalf("CopyRemote tree: %v", err)
	}
	got, err := s.sftpClient.ReadDir(root + "/copy/sub")
	if err != nil {
		t.Fatalf("copied tree incomplete: %v", err)
	}
	if len(got) != 2 { // b.txt + deep
		t.Fatalf("expected 2 entries in copied subdir, got %d", len(got))
	}
}

// Note: cancellation is covered by transfers_test.go and a dedicated
// progressReader/deltaReader unit test — a cancel-mid-I/O test over net.Pipe
// deadlocks because the synchronous pipe can't be interrupted.

// neverReader fails the test (via -timeout) if a wrapped reader is ever
// touched after cancellation.
type neverReader struct{}

func (neverReader) Read(p []byte) (int, error) {
	return 0, errors.New("underlying reader must not be read after cancellation")
}

func TestReaderCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	buf := make([]byte, 8)

	if _, err := (&deltaReader{r: neverReader{}, ctx: ctx}).Read(buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("deltaReader: expected context.Canceled, got %v", err)
	}
	if _, err := (&progressReader{r: neverReader{}, ctx: ctx}).Read(buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("progressReader: expected context.Canceled, got %v", err)
	}
}

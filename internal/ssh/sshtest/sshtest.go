// Package sshtest provides a loopback SSH server for tests. It authenticates
// with any public key and executes a tiny scripting language instead of a real
// shell, so tests can exercise the real SSH client with deterministic output,
// delays, exit codes and aborts.
//
// A command is a ";"-separated list of steps:
//
//	out <text>     write text and a newline to stdout
//	err <text>     write text and a newline to stderr
//	sleep <dur>    wait (a Go duration such as 50ms); aborts if the client leaves
//	exit <n>       stop with exit status n
//	big <bytes>    write that many bytes of 'x' to stdout
//
// A script ends with exit status 0 unless "exit" says otherwise. When the
// client closes the session or connection mid-script the script stops and the
// server records the command as aborted.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// Server is a running loopback SSH server.
type Server struct {
	Addr string
	Port int
	// KeyPath is a private key file accepted by the server and usable as the
	// runner's ssh.key_path.
	KeyPath string

	ln      net.Listener
	mu      sync.Mutex
	started []string
	aborted []string
	wg      sync.WaitGroup
}

// Start launches a server and registers cleanup with t.
func Start(t testing.TB) *Server {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(clientPriv, "sshtest")
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil },
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &Server{Addr: ln.Addr().String(), Port: ln.Addr().(*net.TCPAddr).Port, KeyPath: keyPath, ln: ln}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.serve(conn, cfg)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

// Started returns every command received so far.
func (s *Server) Started() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.started...)
}

// Aborted returns the commands that were cut short by the client.
func (s *Server) Aborted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.aborted...)
}

func (s *Server) serve(nc net.Conn, cfg *ssh.ServerConfig) {
	defer nc.Close()
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)

	connGone := make(chan struct{})
	go func() { _ = conn.Wait(); close(connGone) }()

	var wg sync.WaitGroup
	defer wg.Wait()
	for nch := range chans {
		if nch.ChannelType() != "session" {
			_ = nch.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		ch, chReqs, err := nch.Accept()
		if err != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.session(ch, chReqs, connGone)
		}()
	}
}

func (s *Server) session(ch ssh.Channel, reqs <-chan *ssh.Request, connGone <-chan struct{}) {
	defer ch.Close()
	stop := make(chan struct{})
	var stopOnce sync.Once
	closeStop := func() { stopOnce.Do(func() { close(stop) }) }
	go func() {
		select {
		case <-connGone:
			closeStop()
		case <-stop:
		}
	}()

	for req := range reqs {
		switch req.Type {
		case "exec":
			var payload struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			s.mu.Lock()
			s.started = append(s.started, payload.Command)
			s.mu.Unlock()
			// A client that disconnects or sends a signal/close request
			// ends the channel request loop, which stops the script.
			go func() {
				for r := range reqs {
					if r.WantReply {
						_ = r.Reply(false, nil)
					}
					if r.Type == "signal" {
						closeStop()
					}
				}
				closeStop()
			}()
			code, completed := runScript(ch, payload.Command, stop)
			if !completed {
				s.mu.Lock()
				s.aborted = append(s.aborted, payload.Command)
				s.mu.Unlock()
				return
			}
			status := make([]byte, 4)
			binary.BigEndian.PutUint32(status, uint32(code))
			_, _ = ch.SendRequest("exit-status", false, status)
			return
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func runScript(ch ssh.Channel, script string, stop <-chan struct{}) (code int, completed bool) {
	for _, step := range strings.Split(script, ";") {
		step = strings.TrimSpace(step)
		if step == "" {
			continue
		}
		verb, arg, _ := strings.Cut(step, " ")
		switch verb {
		case "out":
			if _, err := ch.Write([]byte(arg + "\n")); err != nil {
				return 0, false
			}
		case "err":
			if _, err := ch.Stderr().Write([]byte(arg + "\n")); err != nil {
				return 0, false
			}
		case "sleep":
			d, _ := time.ParseDuration(arg)
			select {
			case <-time.After(d):
			case <-stop:
				return 0, false
			}
		case "exit":
			n, _ := strconv.Atoi(arg)
			return n, true
		case "big":
			n, _ := strconv.Atoi(arg)
			buf := []byte(strings.Repeat("x", 8192))
			for n > 0 {
				w := min(n, len(buf))
				if _, err := ch.Write(buf[:w]); err != nil {
					return 0, false
				}
				n -= w
			}
		}
		select {
		case <-stop:
			return 0, false
		default:
		}
	}
	return 0, true
}

package ssh

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/tendant/qifa/internal/config"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// sshServer accepts one public key and reports whether a client got in.
func sshServer(t *testing.T, accepted gossh.PublicKey) string {
	t.Helper()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if bytes.Equal(key.Marshal(), accepted.Marshal()) {
				return nil, nil
			}
			return nil, os.ErrPermission
		},
	}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, chans, reqs, err := gossh.NewServerConn(conn, cfg); err == nil {
					go gossh.DiscardRequests(reqs)
					for ch := range chans {
						ch.Reject(gossh.Prohibited, "no channels")
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// agentWith serves an agent holding key on a unix socket and points
// SSH_AUTH_SOCK at it.
func agentWith(t *testing.T, key ed25519.PrivateKey) {
	t.Helper()
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: key}); err != nil {
		t.Fatal(err)
	}
	// A short path: unix socket paths are limited to ~104 bytes on macOS.
	dir, err := os.MkdirTemp("", "qa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go agent.ServeAgent(keyring, conn)
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock)
}

// writeDefaultKey writes key as ~/.ssh/id_ed25519 under a fresh $HOME.
func writeDefaultKey(t *testing.T, key ed25519.PrivateKey) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	block, err := gossh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
}

func login(t *testing.T, addr string) error {
	t.Helper()
	methods, err := New(config.SSH{}).authMethods(resolvedConfig{})
	if err != nil {
		return err
	}
	client, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{User: "u", Auth: methods, HostKeyCallback: gossh.InsecureIgnoreHostKey()})
	if err == nil {
		client.Close()
	}
	return err
}

// An agent holding only keys the server rejects must not keep the default
// key file from being offered: gpg-agent under systemd, holding no SSH keys,
// broke qifa this way while OpenSSH logged in fine.
func TestAuthFallsBackFromAgentToDefaultKey(t *testing.T) {
	_, good, _ := ed25519.GenerateKey(rand.Reader)
	_, wrong, _ := ed25519.GenerateKey(rand.Reader)
	goodSigner, _ := gossh.NewSignerFromKey(good)
	addr := sshServer(t, goodSigner.PublicKey())
	agentWith(t, wrong)
	writeDefaultKey(t, good)
	if err := login(t, addr); err != nil {
		t.Fatalf("agent with the wrong key + right default key: %v", err)
	}
}

func TestAuthUsesAgentKey(t *testing.T) {
	_, good, _ := ed25519.GenerateKey(rand.Reader)
	_, wrong, _ := ed25519.GenerateKey(rand.Reader)
	goodSigner, _ := gossh.NewSignerFromKey(good)
	addr := sshServer(t, goodSigner.PublicKey())
	agentWith(t, good)
	writeDefaultKey(t, wrong)
	if err := login(t, addr); err != nil {
		t.Fatalf("right key in the agent: %v", err)
	}
}

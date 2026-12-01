package hwlive

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// fakeBox stands in for hwlive-ctl: it records every verb and stdin it was given.
type fakeBox struct {
	verbs []string
	stdin [][]byte
	out   string
	err   error
}

func (f *fakeBox) Run(_ context.Context, verb string, stdin []byte) ([]byte, error) {
	f.verbs = append(f.verbs, verb)
	f.stdin = append(f.stdin, stdin)
	return []byte(f.out), f.err
}

func TestStatusParsesTheBoxLine(t *testing.T) {
	f := &fakeBox{out: "noise\n" + `{"stream":"active","gui":"active","display":"active","relay":"inactive","key_set":true,"key_hint":"…wxyz","since":"Tue"}` + "\n"}
	s, err := (&Client{R: f}).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !s.Live() || !s.KeySet || s.KeyHint != "…wxyz" || s.Relay != "inactive" {
		t.Fatalf("parsed %+v", s)
	}
}

func TestSetKeyGoesOnStdinNeverTheCommandLine(t *testing.T) {
	f := &fakeBox{out: `{"stream":"inactive","key_set":true,"key_hint":"…DEFg"}`}
	if _, err := (&Client{R: f}).SetKey(context.Background(), "  live_123456_abcDEFg \n"); err != nil {
		t.Fatal(err)
	}
	if f.verbs[0] != VerbSetKey || strings.Contains(f.verbs[0], "live_") {
		t.Fatalf("verb %q", f.verbs[0])
	}
	if string(f.stdin[0]) != "live_123456_abcDEFg\n" {
		t.Fatalf("stdin %q", f.stdin[0])
	}
}

func TestSetKeyRefusesBadKeysWithoutCallingTheBox(t *testing.T) {
	f := &fakeBox{}
	for _, k := range []string{"", "short", "live_1;rm -rf /", "live 123 abc", strings.Repeat("a", 129), "key\nTWITCH_STREAM_KEY=x"} {
		if _, err := (&Client{R: f}).SetKey(context.Background(), k); err == nil {
			t.Errorf("accepted %q", k)
		}
	}
	if len(f.verbs) != 0 {
		t.Fatalf("box was called for a refused key: %v", f.verbs)
	}
}

func TestFromEnvOffAndHalfConfigured(t *testing.T) {
	t.Setenv("HWLIVE_SSH_TARGET", "")
	t.Setenv("HWLIVE_SSH_KEY_FILE", "")
	t.Setenv("HWLIVE_SSH_HOST_KEY", "")
	if c, err := FromEnv(); c != nil || err != nil {
		t.Fatalf("unset: %v %v", c, err)
	}
	t.Setenv("HWLIVE_SSH_TARGET", "root@box")
	if _, err := FromEnv(); err == nil {
		t.Fatal("half-configured was accepted")
	}
}

// sshBox is a real SSH server on loopback that behaves like the forced command: it answers exec requests whose command is
// a hwlive-ctl verb, records stdin, and refuses anything else with exit status 64.
func sshBox(t *testing.T, clientPub ssh.PublicKey) (addr string, hostKey ssh.PublicKey, got chan [2]string) {
	t.Helper()
	_, hk, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := ssh.NewSignerFromKey(hk)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if bytes.Equal(k.Marshal(), clientPub.Marshal()) {
			return nil, nil
		}
		return nil, io.EOF
	}}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = make(chan [2]string, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, creqs, _ := nc.Accept()
					go func() {
						for req := range creqs {
							if req.Type != "exec" {
								req.Reply(false, nil)
								continue
							}
							n := binary.BigEndian.Uint32(req.Payload)
							cmd := string(req.Payload[4 : 4+n])
							req.Reply(true, nil)
							in, _ := io.ReadAll(ch)
							got <- [2]string{cmd, string(in)}
							code := uint32(0)
							if cmd == "status" || cmd == "set-key" {
								io.WriteString(ch, `{"stream":"inactive","gui":"active","display":"active","relay":"inactive","key_set":true,"key_hint":"…DEFg","since":""}`+"\n")
							} else {
								io.WriteString(ch.Stderr(), "refused")
								code = 64
							}
							ch.SendRequest("exit-status", false, binary.BigEndian.AppendUint32(nil, code))
							ch.Close()
						}
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String(), hostSigner.PublicKey(), got
}

func writeClientKey(t *testing.T) (path string, pub ssh.PublicKey) {
	t.Helper()
	_, k, _ := ed25519.GenerateKey(rand.Reader)
	blk, err := ssh.MarshalPrivateKey(k, "")
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "id")
	if err := os.WriteFile(path, pem.EncodeToMemory(blk), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := ssh.NewSignerFromKey(k)
	return path, s.PublicKey()
}

func TestSSHRunnerAgainstARealServer(t *testing.T) {
	keyPath, pub := writeClientKey(t)
	addr, hostKey, got := sshBox(t, pub)
	pinned := string(ssh.MarshalAuthorizedKey(hostKey))
	r, err := NewSSHRunner("root@"+addr, keyPath, pinned)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{R: r}
	ctx := context.Background()
	s, err := c.SetKey(ctx, "live_123456_abcDEFg")
	if err != nil {
		t.Fatal(err)
	}
	if g := <-got; g[0] != "set-key" || g[1] != "live_123456_abcDEFg\n" {
		t.Fatalf("server saw %q", g)
	}
	if !s.KeySet || s.KeyHint != "…DEFg" {
		t.Fatalf("status %+v", s)
	}
	// the box refusing a verb surfaces as an error carrying its stderr
	if _, err := c.Start(ctx); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("start: %v", err)
	}
	<-got

	// a different host key is rejected before anything is sent
	_, otherHK, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, _ := ssh.NewSignerFromKey(otherHK)
	bad, _ := NewSSHRunner("root@"+addr, keyPath, string(ssh.MarshalAuthorizedKey(otherSigner.PublicKey())))
	if _, err := (&Client{R: bad}).Status(ctx); err == nil {
		t.Fatal("a wrong pinned host key was accepted")
	}
	select {
	case g := <-got:
		t.Fatalf("server received %q despite the wrong host key", g)
	default:
	}

	// only the five verbs ever leave IDUNA
	if _, err := r.Run(ctx, "rm -rf /", nil); err == nil {
		t.Fatal("a non-verb was sent")
	}
}

// the stream's audio toggle: exactly "audio game" / "audio mixforge" reach the box, anything else is refused before it
func TestSetAudioSendsOnlyTheTwoVerbs(t *testing.T) {
	f := &fakeBox{out: `{"stream":"active","audio":"mixforge"}`}
	c := &Client{R: f}
	s, err := c.SetAudio(context.Background(), AudioMixforge)
	if err != nil || s.AudioMode() != AudioMixforge || f.verbs[0] != "audio mixforge" {
		t.Fatalf("mixforge: %v %+v %v", err, s, f.verbs)
	}
	f.out = `{"stream":"active","audio":"game"}`
	if s, err = c.SetAudio(context.Background(), AudioGame); err != nil || s.AudioMode() != AudioGame || f.verbs[1] != "audio game" {
		t.Fatalf("game: %v %+v %v", err, s, f.verbs)
	}
	for _, m := range []string{"", "MIXFORGE", "mixforge;reboot", "game\nstop"} {
		if _, err := c.SetAudio(context.Background(), m); err == nil {
			t.Errorf("accepted %q", m)
		}
	}
	if len(f.verbs) != 2 {
		t.Fatalf("box called for a refused mode: %v", f.verbs)
	}
	if (Status{}).AudioMode() != AudioGame {
		t.Fatal("an older box (no audio field) reads as game")
	}
	if _, err := (&SSHRunner{}).Run(context.Background(), "audio reboot", nil); err == nil || !strings.Contains(err.Error(), "not a hwlive-ctl verb") {
		t.Fatalf("the SSH runner must refuse other audio verbs: %v", err)
	}
}

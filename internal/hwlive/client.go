// Package hwlive is IDUNA's side of Hammer World Live step 3 (IFC-003: Iduna -> stream control).
//
// The stream runs on the game box (play.okemily.com), not here. IDUNA reaches it over SSH with a key that root's
// authorized_keys on that box binds to one forced command, /usr/local/sbin/hwlive-ctl (PARENA
// ops/hammer_world_live/hwlive-ctl.sh). That command takes exactly five verbs -- status, start, stop, set-key,
// clear-key -- and status answers one JSON line. So this key cannot do anything else on the box, whatever IDUNA sends.
//
// The Twitch stream key is never stored here: set-key writes it to /etc/hwlive/twitch.env on the box (root:hwlive 0640),
// and status reports only its last four characters. IDUNA's own rule against asking Twitch for a stream-key OAuth scope
// (I8, identity federation) is untouched: this key is typed in by the operator, it does not come from a viewer's login.
//
// Config (all three required, or the back office page says "not configured"):
//
//	HWLIVE_SSH_TARGET     root@play.okemily.com[:22]
//	HWLIVE_SSH_KEY_FILE   private key whose public half is the forced-command line on the box
//	HWLIVE_SSH_HOST_KEY   the box's pinned host key, "ssh-ed25519 AAAA..." (ssh-keyscan -t ed25519 <host>)
package hwlive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// Verbs hwlive-ctl accepts. Nothing outside this set is ever sent.
const (
	VerbStatus   = "status"
	VerbStart    = "start"
	VerbStop     = "stop"
	VerbSetKey   = "set-key"
	VerbClearKey = "clear-key"
	// the stream's audio (founder 2026-12-01: "a toggle for mixforge overriding the game audio"): sent as "audio game" or
	// "audio mixforge", nothing else
	VerbAudioGame     = "audio game"
	VerbAudioMixforge = "audio mixforge"
)

// Audio modes: the game's own sound, or MIXFORGE's on-air DJ mix overriding it while a DJ is on air.
const (
	AudioGame     = "game"
	AudioMixforge = "mixforge"
)

// Status is hwlive-ctl's one JSON line.
type Status struct {
	Stream  string `json:"stream"`  // systemd state of hwlive-stream: active, inactive, failed, activating...
	GUI     string `json:"gui"`     // hwlive-gui (Chrome on the virtual display)
	Display string `json:"display"` // hwlive-display (Xvfb :99)
	Relay   string `json:"relay"`   // hwlive-relay (chat -> MUD); inactive until step 4 is installed
	KeySet  bool   `json:"key_set"`
	KeyHint string `json:"key_hint"` // "…abcd", never more
	Since   string `json:"since"`    // when hwlive-stream last became active
	Audio   string `json:"audio"`    // "game" or "mixforge" (hwlive-ctl audio); "" from a box older than the toggle
}

// AudioMode is the stream's audio mode, "game" when the box does not say.
func (s Status) AudioMode() string {
	if s.Audio == AudioMixforge {
		return AudioMixforge
	}
	return AudioGame
}

// Live reports whether the stream process is running.
func (s Status) Live() bool { return s.Stream == "active" }

// Runner runs one hwlive-ctl verb on the box. The SSH client is the real one; tests use a fake.
type Runner interface {
	Run(ctx context.Context, verb string, stdin []byte) (stdout []byte, err error)
}

// Client is the back office's handle on the stream.
type Client struct {
	R Runner
}

// FromEnv builds a client from the HWLIVE_SSH_* variables. It returns nil, nil when none are set (the feature is off),
// and an error when they are set but unusable, so a half-done config is loud at boot rather than at the first click.
func FromEnv() (*Client, error) {
	target, keyFile, hostKey := os.Getenv("HWLIVE_SSH_TARGET"), os.Getenv("HWLIVE_SSH_KEY_FILE"), os.Getenv("HWLIVE_SSH_HOST_KEY")
	if target == "" && keyFile == "" && hostKey == "" {
		return nil, nil
	}
	if target == "" || keyFile == "" || hostKey == "" {
		return nil, errors.New("hwlive: HWLIVE_SSH_TARGET, HWLIVE_SSH_KEY_FILE and HWLIVE_SSH_HOST_KEY must all be set")
	}
	r, err := NewSSHRunner(target, keyFile, hostKey)
	if err != nil {
		return nil, err
	}
	return &Client{R: r}, nil
}

func (c *Client) do(ctx context.Context, verb string, stdin []byte) (Status, error) {
	out, err := c.R.Run(ctx, verb, stdin)
	if err != nil {
		return Status{}, err
	}
	line := strings.TrimSpace(string(out))
	if i := strings.LastIndexByte(line, '\n'); i >= 0 {
		line = line[i+1:]
	}
	var s Status
	if err := json.Unmarshal([]byte(line), &s); err != nil {
		return Status{}, fmt.Errorf("hwlive: unreadable status from the box: %w", err)
	}
	return s, nil
}

func (c *Client) Status(ctx context.Context) (Status, error) { return c.do(ctx, VerbStatus, nil) }
func (c *Client) Start(ctx context.Context) (Status, error)  { return c.do(ctx, VerbStart, nil) }
func (c *Client) Stop(ctx context.Context) (Status, error)   { return c.do(ctx, VerbStop, nil) }

// SetAudio switches the stream's audio between the game and MIXFORGE; any other mode is refused here, before the box.
func (c *Client) SetAudio(ctx context.Context, mode string) (Status, error) {
	switch mode {
	case AudioGame:
		return c.do(ctx, VerbAudioGame, nil)
	case AudioMixforge:
		return c.do(ctx, VerbAudioMixforge, nil)
	}
	return Status{}, fmt.Errorf("hwlive: audio mode %q is not game or mixforge", mode)
}
func (c *Client) ClearKey(ctx context.Context) (Status, error) {
	return c.do(ctx, VerbClearKey, nil)
}

// ValidKey is the same rule hwlive-ctl enforces, checked here first so a typo gets a clear message without a round trip.
func ValidKey(k string) bool {
	if len(k) < 8 || len(k) > 128 {
		return false
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// SetKey sends the key on stdin (never on the command line, so it is not in the box's process list or auth log).
func (c *Client) SetKey(ctx context.Context, key string) (Status, error) {
	key = strings.TrimSpace(key)
	if !ValidKey(key) {
		return Status{}, errors.New("a Twitch stream key is 8-128 characters of letters, digits, _ and -")
	}
	return c.do(ctx, VerbSetKey, []byte(key+"\n"))
}

// SSHRunner is the real Runner: one SSH session per verb, host key pinned.
type SSHRunner struct {
	addr string
	cfg  *ssh.ClientConfig
}

// NewSSHRunner parses user@host[:port], the private key file and the pinned host key.
func NewSSHRunner(target, keyFile, pinnedHostKey string) (*SSHRunner, error) {
	user, host, ok := strings.Cut(target, "@")
	if !ok || user == "" || host == "" {
		return nil, fmt.Errorf("hwlive: HWLIVE_SSH_TARGET %q is not user@host[:port]", target)
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "22")
	}
	pem, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("hwlive: reading the SSH key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		return nil, fmt.Errorf("hwlive: parsing the SSH key: %w", err)
	}
	// accepts "ssh-ed25519 AAAA..." or a known_hosts-style "host ssh-ed25519 AAAA..."
	f := strings.Fields(pinnedHostKey)
	if len(f) == 3 {
		f = f[1:]
	}
	pinned, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.Join(f, " ")))
	if err != nil {
		return nil, fmt.Errorf("hwlive: parsing HWLIVE_SSH_HOST_KEY: %w", err)
	}
	return &SSHRunner{addr: host, cfg: &ssh.ClientConfig{
		User:              user,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback:   ssh.FixedHostKey(pinned),
		HostKeyAlgorithms: []string{pinned.Type()},
		Timeout:           10 * time.Second,
	}}, nil
}

func (s *SSHRunner) Run(ctx context.Context, verb string, stdin []byte) ([]byte, error) {
	switch verb {
	case VerbStatus, VerbStart, VerbStop, VerbSetKey, VerbClearKey, VerbAudioGame, VerbAudioMixforge:
	default:
		return nil, fmt.Errorf("hwlive: %q is not a hwlive-ctl verb", verb)
	}
	d := net.Dialer{Timeout: s.cfg.Timeout}
	conn, err := d.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, fmt.Errorf("hwlive: reaching the box: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	}
	cc, chans, reqs, err := ssh.NewClientConn(conn, s.addr, s.cfg)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("hwlive: SSH to the box: %w", err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()
	sess, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("hwlive: SSH session: %w", err)
	}
	defer sess.Close()
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	if stdin != nil {
		sess.Stdin = bytes.NewReader(stdin)
	}
	if err := sess.Run(verb); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("hwlive-ctl %s: %s", verb, msg)
	}
	return out.Bytes(), nil
}

package computerlink

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/revyl/cli/internal/filelock"
)

const (
	// SSHKeyFile and SSHKnownHostsFile are the files in an SSHState directory
	// that an ssh configuration names.
	SSHKeyFile        = "id_ed25519"
	SSHKnownHostsFile = "known_hosts"

	// sshStateIdle is how long after its last use the key and a connection's
	// host key stay. ssh may have loaded the key before its proxy ran, so a
	// proxy reuses the key it finds and never replaces it.
	sshStateIdle = 2 * time.Minute

	// sshKeyRetired is an idle key about to be deleted. An ssh that loaded it
	// just before has a proxy starting, which takes it back within the grace.
	sshKeyRetired      = "id_ed25519.retired"
	sshKeyRetiredGrace = 5 * time.Second
)

// SSHState is the directory an ssh process and its proxy share: the key pair
// ssh signs in with, and the host key of each connection being opened. Every
// SSH server in a computer admits one connection, so neither file opens
// anything once its connection exists.
type SSHState struct{ Directory string }

func (s SSHState) path(name string) string { return filepath.Join(s.Directory, name) }

func (s SSHState) locked(ctx context.Context, update func() error) error {
	unlock, err := filelock.Acquire(ctx, s.path("lock"))
	if err != nil {
		return err
	}
	defer unlock()
	return update()
}

// PublicKey returns the key pair's public half as an authorized_keys line,
// creating the pair when there is none.
func (s SSHState) PublicKey(ctx context.Context) (string, error) {
	if err := os.MkdirAll(s.Directory, 0o700); err != nil {
		return "", err
	}
	var line string
	err := s.locked(ctx, func() error {
		signer, err := s.signer()
		if err != nil {
			return err
		}
		line = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
		return nil
	})
	return line, err
}

func (s SSHState) signer() (ssh.Signer, error) {
	if _, err := os.Stat(s.path(SSHKeyFile)); errors.Is(err, fs.ErrNotExist) {
		if err := os.Rename(s.path(sshKeyRetired), s.path(SSHKeyFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	now := time.Now()
	data, err := os.ReadFile(s.path(SSHKeyFile))
	if err == nil {
		if err := os.Chtimes(s.path(SSHKeyFile), now, now); err != nil {
			return nil, err
		}
		return ssh.ParsePrivateKey(data)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(s.path(SSHKeyFile), pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(private)
}

// Trust makes ssh accept hostKey, and only keys added here, for host.
func (s SSHState) Trust(ctx context.Context, host, hostKey string) error {
	key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(hostKey))
	if err != nil || len(rest) != 0 {
		return errors.New("the computer sent an unreadable SSH host key")
	}
	return s.locked(ctx, func() error {
		line := fmt.Sprintf("%s,%s %s %d", host, strings.ToLower(host), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), time.Now().Unix())
		return s.writeKnownHosts(append(s.recentKnownHosts(), line))
	})
}

// Tidy removes the host keys and the key pair no connection used lately. A key
// whose removal ctx interrupts stays for the next connection to use or remove.
func (s SSHState) Tidy(ctx context.Context) error {
	retired := false
	err := s.locked(ctx, func() error {
		if err := s.writeKnownHosts(s.recentKnownHosts()); err != nil {
			return err
		}
		used, err := os.Stat(s.path(SSHKeyFile))
		if err != nil || time.Since(used.ModTime()) < sshStateIdle {
			return nil
		}
		retired = true
		return os.Rename(s.path(SSHKeyFile), s.path(sshKeyRetired))
	})
	if err != nil || !retired {
		return err
	}
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(sshKeyRetiredGrace):
	}
	return s.locked(ctx, func() error {
		if err := os.Remove(s.path(sshKeyRetired)); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

func (s SSHState) recentKnownHosts() []string {
	data, _ := os.ReadFile(s.path(SSHKnownHostsFile))
	var recent []string
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		added, err := strconv.ParseInt(fields[len(fields)-1], 10, 64)
		if err == nil && time.Since(time.Unix(added, 0)) < sshStateIdle {
			recent = append(recent, strings.TrimSpace(line))
		}
	}
	return recent
}

func (s SSHState) writeKnownHosts(lines []string) error {
	temporary := s.path(SSHKnownHostsFile + ".new")
	if err := os.WriteFile(temporary, []byte(strings.Join(append(lines, ""), "\n")), 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, s.path(SSHKnownHostsFile))
}

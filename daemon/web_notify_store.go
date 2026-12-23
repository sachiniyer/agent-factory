package daemon

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/webpush"
)

// webNotifyFileName holds the web-notification state (#8796) under the AF
// home, mode 0600: the VAPID private key, the devices that opted in, and which
// request each session was last announced for. Every field but the times is a
// secret. af bug-report collects a fixed list of files and never this one.
const webNotifyFileName = "web-notifications.json"

// maxWebNotifyDevices bounds the devices that may opt in.
const maxWebNotifyDevices = 20

// errWebNotifyUnreadable names the file, never its content, so whoever reads
// the log or the route's error knows what to repair.
func errWebNotifyUnreadable(path string) error {
	return fmt.Errorf("web notifications are off: %s could not be read; repair or remove it, then turn notifications on again", path)
}

type webNotifyDevice struct {
	webpush.Subscription
	CreatedAt time.Time `json:"created_at"`
}

type webNotifyState struct {
	VAPIDKey string            `json:"vapid_private_key,omitempty"`
	Devices  []webNotifyDevice `json:"devices,omitempty"`
	// Notified maps a session id to the request last announced for it. An
	// entry lives as long as that session has a request open, however long.
	Notified map[string]webNotified `json:"notified,omitempty"`
}

// webNotified identifies an announced request: its SetAt, and its Origin so a
// re-stamp of the same automatic request is recognised as the same thing.
type webNotified struct {
	SetAt  time.Time `json:"set_at"`
	Origin string    `json:"origin,omitempty"`
}

type webNotifyStore struct {
	path string // tests; "" means <AF home>/web-notifications.json
	// duringWrite runs inside locked, after fn and before the write: tests
	// use it to observe while the record is being written.
	duringWrite func()
}

func (s *webNotifyStore) filePath() (string, error) {
	if s.path != "" {
		return s.path, nil
	}
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, webNotifyFileName), nil
}

// locked runs fn on the state read fresh under its file lock and writes it
// back atomically, 0600, when fn says so. Errors never quote the file.
func (s *webNotifyStore) locked(fn func(st *webNotifyState) (write bool, err error)) error {
	return s.lockedThen(fn, nil)
}

// lockedThen is locked with then run under the same lock once the state is
// durable (written, or unchanged): a caller that mirrors the state in memory
// does it there, so a concurrent writer cannot interleave between the write
// and the mirror.
func (s *webNotifyStore) lockedThen(fn func(st *webNotifyState) (write bool, err error), then func(st *webNotifyState)) error {
	path, err := s.filePath()
	if err != nil {
		return err
	}
	return config.WithFileLock(path, func() error {
		var st webNotifyState
		data, err := os.ReadFile(path)
		switch {
		case os.IsNotExist(err):
		case err != nil:
			return errWebNotifyUnreadable(path)
		default:
			if json.Unmarshal(data, &st) != nil {
				return errWebNotifyUnreadable(path)
			}
		}
		write, err := fn(&st)
		if err != nil {
			return err
		}
		if write {
			if s.duringWrite != nil {
				s.duringWrite()
			}
			out, err := json.Marshal(st)
			if err != nil {
				return err
			}
			if err := config.AtomicWriteFileRefusingLink(path, out, 0o600); err != nil {
				return err
			}
		}
		if then != nil {
			then(&st)
		}
		return nil
	})
}

// keys returns the VAPID key pair, generating and storing it on first use.
// Generating a key contacts nothing. A stored key that cannot be parsed is
// replaced, and the devices subscribed with it are dropped (dropped is true):
// a push service refuses them under any other key.
func (s *webNotifyStore) keys(then func(st *webNotifyState)) (keys *webpush.Keys, dropped bool, err error) {
	err = s.lockedThen(func(st *webNotifyState) (bool, error) {
		if st.VAPIDKey != "" {
			raw, err := base64.RawURLEncoding.DecodeString(st.VAPIDKey)
			if err == nil {
				if keys, err = webpush.ParseKeys(raw); err == nil {
					return false, nil
				}
			}
			dropped = len(st.Devices) > 0
			st.Devices = nil
		}
		k, err := webpush.NewKeys()
		if err != nil {
			return false, err
		}
		keys = k
		st.VAPIDKey = base64.RawURLEncoding.EncodeToString(k.PrivateBytes())
		return true, nil
	}, then)
	return keys, dropped, err
}

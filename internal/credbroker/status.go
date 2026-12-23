package credbroker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/afhome"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/hashutil"
)

// StatusDirName is the broker's status root under the agent-factory home. It is
// a sibling of the account registry, never inside it: an account directory is
// the agent's own home, and `af accounts list` enumerates the registry.
const StatusDirName = "account-broker"

// statusVersion is the status file's schema version.
const statusVersion = 1

// State is the broker's verdict on one account.
type State string

const (
	// StateOK: the last look found a fresh login, or the last refresh succeeded.
	StateOK State = "ok"
	// StateRefreshFailed: a refresh failed and will be retried with backoff.
	StateRefreshFailed State = "refresh_failed"
	// StateLoginRequired: the login is gone or dead (the provider refused the
	// refresh token). Nothing af does revives it; an operator must log in
	// again. The verdict holds until the credential file changes.
	StateLoginRequired State = "login_required"
	// StateUnsupported: af cannot refresh this account — an unknown credential
	// format, a Keychain login, a non-file codex store. Fail closed: no refresh,
	// registry untouched. The verdict holds until the credential file changes.
	StateUnsupported State = "unsupported"
)

// Label is the state as an operator reads it.
func (s State) Label() string {
	switch s {
	case StateOK:
		return "ok"
	case StateRefreshFailed:
		return "refresh failed"
	case StateLoginRequired:
		return "login required"
	case StateUnsupported:
		return "refresh unsupported"
	}
	return string(s)
}

// Status is the broker's durable record for one account. It carries no
// credential material: times, a state, and a message built from fixed text, an
// HTTP status and a sanitized OAuth error code. CredentialVersion is a SHA-256
// digest of the credential file a verdict was reached on, so a terminal verdict
// can be held until the file changes; a digest reveals nothing about a token.
type Status struct {
	Version           int       `json:"version"`
	Agent             string    `json:"agent"`
	Name              string    `json:"name"`
	State             State     `json:"state"`
	Message           string    `json:"message,omitempty"`
	LastAttemptAt     time.Time `json:"last_attempt_at,omitzero"`
	LastSuccessAt     time.Time `json:"last_success_at,omitzero"`
	AccessExpiresAt   time.Time `json:"access_expires_at,omitzero"`
	NextAttemptAt     time.Time `json:"next_attempt_at,omitzero"`
	Failures          int       `json:"failures,omitempty"`
	CredentialVersion string    `json:"credential_version,omitempty"`
}

// sameAs reports whether two statuses differ only in their attempt time, so an
// idle tick on a fresh login does not rewrite the file every minute.
func (s Status) sameAs(o Status) bool {
	s.Version, o.Version = statusVersion, statusVersion
	s.LastAttemptAt, o.LastAttemptAt = time.Time{}, time.Time{}
	return s.Agent == o.Agent && s.Name == o.Name && s.State == o.State && s.Message == o.Message &&
		s.LastSuccessAt.Equal(o.LastSuccessAt) && s.AccessExpiresAt.Equal(o.AccessExpiresAt) &&
		s.NextAttemptAt.Equal(o.NextAttemptAt) && s.Failures == o.Failures &&
		s.CredentialVersion == o.CredentialVersion
}

// StatusPath is where the broker records acct's status under home.
func StatusPath(home, agent, name string) (string, error) {
	if !Rotating(agent) {
		return "", fmt.Errorf("agent %q is not brokered", agent)
	}
	if err := agentaccount.ValidateName(name); err != nil {
		return "", err
	}
	if home == "" {
		return "", errors.New("no agent-factory home")
	}
	return filepath.Join(home, StatusDirName, agent, name+".json"), nil
}

// Summary is the one line every surface renders for a status: its label, then
// why — "refresh failed: HTTP 503", "login required: …".
func (s Status) Summary() string {
	msg := strings.TrimPrefix(s.Message, s.State.Label()+": ")
	if msg == "" {
		return s.State.Label()
	}
	return s.State.Label() + ": " + msg
}

// Current returns acct's recorded status only while it still describes the
// account as it is now, so a surface never shows a verdict about a login that
// has since changed: the broker stopped refreshing it when its last off-box
// scope went away, and the agent or a fresh login rewrote the file since.
//
//   - A verdict about a credential file (CredentialVersion set) is current while
//     the file still holds exactly those bytes. The file is read to digest it,
//     under the same bound the broker reads it with; nothing of it is kept.
//   - "login required" because the file was missing is current while it still
//     is.
//   - A verdict about the platform or the agent's own config (claude on macOS,
//     codex's credential store) carries no version and stays current.
func Current(home string, acct Account) (Status, bool, error) {
	st, ok, err := ReadStatus(home, acct.Agent, acct.Name)
	if err != nil || !ok {
		return Status{}, false, err
	}
	rel, _ := CredentialFile(acct.Agent)
	data, readErr := readCredential(filepath.Join(acct.Dir, rel))
	switch {
	case st.CredentialVersion != "":
		if readErr != nil || hashutil.SHA256Hex(data) != st.CredentialVersion {
			return Status{}, false, nil
		}
	case st.State == StateLoginRequired:
		if !errors.Is(readErr, fs.ErrNotExist) {
			return Status{}, false, nil
		}
	case st.State == StateOK:
		// An ok status from before versions were recorded cannot be tied to
		// the file; say nothing rather than vouch for a login it never saw.
		return Status{}, false, nil
	}
	return st, true, nil
}

// ReadStatus returns the broker's recorded status for one account, and false
// when the broker has never recorded one (the account backs no off-box scope,
// or never has since this af started brokering).
func ReadStatus(home, agent, name string) (Status, bool, error) {
	path, err := StatusPath(home, agent, name)
	if err != nil {
		return Status{}, false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Status{}, false, nil
	}
	if err != nil {
		return Status{}, false, err
	}
	var st Status
	if err := json.Unmarshal(data, &st); err != nil {
		return Status{}, false, fmt.Errorf("the credential broker's status file %s is not valid JSON", path)
	}
	if st.Version != statusVersion {
		return Status{}, false, fmt.Errorf("the credential broker's status file %s is version %d; this af reads %d", path, st.Version, statusVersion)
	}
	return st, true, nil
}

func (b *Broker) loadStatus(acct Account) (Status, bool) {
	st, ok, err := ReadStatus(b.home, acct.Agent, acct.Name)
	if err != nil {
		return Status{}, false
	}
	return st, ok
}

func (b *Broker) saveStatus(acct Account, st Status) error {
	path, err := StatusPath(b.home, acct.Agent, acct.Name)
	if err != nil {
		return err
	}
	st.Version = statusVersion
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	// Guarded: the status root is under the AF home, and a daemon whose home
	// was deleted must not re-create it here (#3845).
	if err := afhome.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeFileAtomic0600(path, append(data, '\n'))
}

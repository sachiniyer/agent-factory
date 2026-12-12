package session

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// `af sessions kill --forget-record` on an off-box row (#8339).
//
// The local verdict proves from the worktree that a kill cannot finish. An
// off-box row has no such proof to offer: its teardown is delete_cmd and an ssh
// reap against a machine that may no longer exist. After the operator destroys
// that machine through its provider, the kill can never complete and only the
// operator knows why. So the flag takes their word for a row whose kill is
// already recorded, and the drop says what af could not check.

// ForgetOffBoxDetail is the basis of an operator-asserted forget. It travels to
// the caller and to the daemon log with the remote identity af left behind.
const ForgetOffBoxDetail = "its kill was recorded but never finished, and af cannot verify the remote sandbox from here — you are asserting that it is gone or that you will remove it yourself"

// offBoxForgettable reports a backend whose runtime lives on another machine, so
// its teardown can fail for good when that machine is gone. Docker is excluded:
// its engine answers on this host, so a kill can settle a missing container.
func offBoxForgettable(backendType string) bool {
	kind, ok := sandboxBackendKindForType(backendType)
	return ok && kind != BackendDocker
}

// forgetOffBoxTombstoned classifies a kill-tombstoned row that owns no local
// worktree.
func forgetOffBoxTombstoned(data *InstanceData) (verdict ForgetKillVerdict, detail, occupant string) {
	if offBoxForgettable(data.BackendType) {
		return ForgetKillEligible, ForgetOffBoxDetail, ""
	}
	return ForgetKillUnproven, "the row has no local worktree — af cannot prove what its kill's teardown would do", ""
}

// ReleaseForgottenRuntime drops the LOCAL half of an off-box session whose record
// was just forgotten: a resume_cmd still running for it, the REST client, and the
// ssh transport with its supervisor and socket. It runs nothing remote, and it
// drops the teardown handle so nothing holding this instance can later.
func (i *Instance) ReleaseForgottenRuntime() {
	i.cancelHostWake()
	i.mu.Lock()
	srv, rc := i.agentSrv, i.remoteClient
	i.agentSrv, i.remoteClient, i.runtimeTeardown = nil, nil, nil
	i.touchLocked()
	i.mu.Unlock()
	if rs, ok := srv.(*remoteAgentServer); ok {
		rs.quiesce()
	}
	if rc != nil {
		rc.closeIdleConnections()
	}
	if p := i.sandboxProvisioner(); p != nil {
		p.reapMu.Lock()
		p.stopTunnel()
		p.reapMu.Unlock()
	}
}

// ForgottenRemote is the remote state a forgotten record was af's only pointer
// to. None of it was checked.
type ForgottenRemote struct {
	// Host is where the sandbox was reached, "" when the record names none.
	Host string
	// SessionDir is af's directory on that host.
	SessionDir string
	// SandboxLabel is the --name the hook scripts were given, which is how the
	// provider knows the sandbox.
	SandboxLabel string
}

func (r ForgottenRemote) String() string {
	orUnknown := func(s string) string {
		if s == "" {
			return "not recorded"
		}
		return s
	}
	return fmt.Sprintf("host %s, remote session directory %s, sandbox label %s",
		orUnknown(r.Host), orUnknown(r.SessionDir), orUnknown(r.SandboxLabel))
}

// ForgottenRemoteState reads a record's remote identity for the operator. It
// returns ok=false for a row whose runtime is on this machine. The sandbox
// backend's ssh_command is operator-private, so its host is left unnamed.
func ForgottenRemoteState(data InstanceData) (state ForgottenRemote, ok bool) {
	if !offBoxForgettable(data.BackendType) {
		return ForgottenRemote{}, false
	}
	if p := ForgetRecordWorkspace(data); p != nil {
		state.Host = p.Host
		if p.Location != "" {
			state.SessionDir = path.Dir(p.Location)
		}
	}
	rc := data.cleanupRecord()
	if rc == nil || rc.Hook == nil {
		return state, true
	}
	h := rc.Hook
	state.SandboxLabel = h.Slug
	switch {
	case h.Host != "":
		state.Host = h.Host
		if h.User != "" {
			state.Host = h.User + "@" + state.Host
		}
		if h.Port != 0 && h.Port != sshDefaultPort {
			state.Host += ":" + strconv.Itoa(h.Port)
		}
	case h.Endpoint != nil && state.Host == "":
		// Only the authority: the rest of a launch_cmd URL may carry a secret.
		if u, err := url.Parse(h.Endpoint.URL); err == nil {
			state.Host = u.Host
		}
	}
	return state, true
}

// cleanupRecord is the record's teardown identity, from whichever of the two
// places it was decoded or staged into.
func (data *InstanceData) cleanupRecord() *RuntimeCleanupData {
	if data.RuntimeCleanup != nil {
		return data.RuntimeCleanup
	}
	return data.runtimeCleanup
}

// HookHostPinShape reports whether dir is one of af's pins — a directory holding
// exactly one regular file named known_hosts, which is what
// hookProvisionKnownHosts writes and all it writes — and returns that file's
// identity.
//
// A positive identity test, not a negative one. A caller removes only a
// directory it has PROVEN af created; an unreadable or unexpected shape means
// "not proven", which spares it.
func HookHostPinShape(dir string) (fs.FileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("its contents could not be listed: %w", err)
	}
	if len(entries) != 1 || entries[0].Name() != HookHostsPinFileName || !entries[0].Type().IsRegular() {
		return nil, fmt.Errorf("it does not hold exactly one regular %s file, so af did not write it", HookHostsPinFileName)
	}
	info, err := entries[0].Info()
	if err != nil {
		return nil, fmt.Errorf("its pinned %s could not be read: %w", HookHostsPinFileName, err)
	}
	return info, nil
}

// ForgottenHostPin is the host-key pin a record claims, as it stood before the
// record was dropped.
type ForgottenHostPin struct {
	Slug string
	Dir  string
	key  fs.FileInfo
}

// ForgottenHostPinFor returns the pin the record owns, or nil when it owns none.
// HasKnownHostsDir is the ownership claim: only provision_cmd writes a pin, and a
// launch_cmd row claiming the directory would name another session's.
func ForgottenHostPinFor(data InstanceData) (*ForgottenHostPin, error) {
	rc := data.cleanupRecord()
	if rc == nil || rc.Hook == nil || !rc.Hook.HasKnownHostsDir {
		return nil, nil
	}
	slug := rc.Hook.Slug
	if slug == "" || Slugify(slug) != slug {
		return nil, fmt.Errorf("the record's slug %q is not one af writes", slug)
	}
	dir, err := hookProvisionSessionDir(slug)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	key, err := HookHostPinShape(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return &ForgottenHostPin{Slug: slug, Dir: dir, key: key}, nil
}

// Remove deletes the pin if it is still the one this value was read from. A
// rewritten key means another session provisioned against the slug since. The
// file and then the empty directory go by name, so nothing else can go with them.
func (p *ForgottenHostPin) Remove() error {
	key, err := HookHostPinShape(p.Dir)
	if err != nil {
		return err
	}
	if !os.SameFile(key, p.key) || key.Size() != p.key.Size() || !key.ModTime().Equal(p.key.ModTime()) {
		return errors.New("it was rewritten since the record was read, so another session is using it")
	}
	if err := os.Remove(filepath.Join(p.Dir, HookHostsPinFileName)); err != nil {
		return err
	}
	return os.Remove(p.Dir)
}

// HookHostSlugs returns every pin slug a record may still need: the one its title
// produces, and the one its cleanup handle recorded, which a rename leaves behind.
func HookHostSlugs(data InstanceData) []string {
	slugs := []string{Slugify(data.Title)}
	if rc := data.cleanupRecord(); rc != nil && rc.Hook != nil && strings.TrimSpace(rc.Hook.Slug) != "" {
		slugs = append(slugs, rc.Hook.Slug)
	}
	return slugs
}

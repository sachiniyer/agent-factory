package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// instanceRuntimeMachine is a package var so a test can place a restored row on a
// machine without provisioning one.
var instanceRuntimeMachine = func(i *session.Instance) (session.RuntimeMachine, bool) { return i.RuntimeMachine() }

// The machine taint (#5571 W7.8, design steer and reviews on #6433). Once code
// the operator did not place has been placed on a machine, that machine gives no
// push credential until the operator attests its users were recreated or wiped
// (`af hosts reset-trust`). The WHOLE machine, whichever login the code ran as:
// af can't prove a user is unprivileged, and a sudo-capable one reads the rest.
// It replaces tracking session ROWS through create, failure, replacement, archive
// and kill: residue of code that ran on a host outlives every one of those.
//
//   - Recorded BEFORE any of the code can run: session.PlacementRecorder, called
//     by NewInstance and by a re-provision ahead of the backend; a record that
//     can't be written refuses the provision. Recorded again with the address the
//     runtime dialed. A restored row the operator didn't place is recorded too,
//     and no push credential is answered until every one of those records is.
//   - Never UNPROVEN: while any host is licensed, a placement onto a machine af
//     can't identify is refused at placement; with none licensed, it is recorded
//     as UNCONFIRMED, with what af knows of it (its names, or nothing for a
//     sandbox.ssh ssh can't confirm). No entry matches every machine at grant
//     time, but an unconfirmed one can't be shown to be another machine, so no
//     host can be licensed while one exists (refuseLicensingTainted).
//   - RESETS ARE DURABLE: a reset records what it cleared, so the restore pass
//     never re-imports a cleared placement on the next start.
//   - MONOTONE: nothing but a reset removes a taint. Each placement is its own
//     entry, so a reset of one machine can't discard another's.
//   - SHARED SAFELY: every read and every read-modify-write runs under an
//     exclusive flock on the ledger (config.WithFileLock), with no cached copy,
//     so a second daemon on the same AF home (an upgrade overlap) neither drops
//     nor misses a taint. A ledger that can't be read taints every machine.

const (
	pushTaintFileName = "push-credential-taints.json"
	// sandboxTrustTarget is the reset and report name of the sandbox.ssh target.
	sandboxTrustTarget = "sandbox.ssh"
)

// pushTaint is one placement on a machine, kept until reset.
type pushTaint struct {
	ID        string                  `json:"id"`
	SessionID string                  `json:"session_id"`
	Title     string                  `json:"title,omitempty"`
	Why       string                  `json:"why"`
	Identity  session.MachineIdentity `json:"identity"`
	Since     time.Time               `json:"since"`
	// Target is the host or sandbox.ssh command the placement named, for context.
	Target string `json:"target,omitempty"`
	// Unconfirmed, when set, says why af couldn't establish the machine: the
	// entry blocks licensing every host until it is reset.
	Unconfirmed string `json:"unconfirmed,omitempty"`
}

func (t pushTaint) String() string {
	if t.Unconfirmed != "" {
		return fmt.Sprintf("session %q (%s), %s, ran on %s since %s, which af can't show is another machine (%s) [entry %s]",
			t.Title, t.SessionID, t.Why, orUnknown(t.Target), t.Since.UTC().Format(time.RFC3339), t.Unconfirmed, t.ID)
	}
	return fmt.Sprintf("tainted since %s by session %q (%s), %s [entry %s]", t.Since.UTC().Format(time.RFC3339), t.Title, t.SessionID, t.Why, t.ID)
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "a target af couldn't name"
	}
	return s
}

// pushLedger is the persisted ledger: the live taints, and the acknowledgements
// of every reset (the entries it cleared).
type pushLedger struct {
	Taints  []pushTaint `json:"taints"`
	Cleared []pushTaint `json:"cleared,omitempty"`
}

// taintID names an entry stably: its session, its machine and when it was made.
func taintID(sessionID string, id session.MachineIdentity, since time.Time) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + strings.Join(id.Names, ",") + "\x00" + strings.Join(id.Addrs, ",") + "\x00" + since.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:6])
}

// pushTaintState is the durable taint ledger.
type pushTaintState struct {
	// path overrides where the ledger persists (tests); "" means
	// <AF home>/push-credential-taints.json.
	path string

	// restored is set once every restored row's placement has been recorded:
	// until then, no push credential is answered. restoreMu serializes retries.
	restored  atomic.Bool
	restoreMu sync.Mutex
}

func (s *pushTaintState) filePath() (string, error) {
	if s.path != "" {
		return s.path, nil
	}
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, pushTaintFileName), nil
}

// locked runs fn on the ledger read fresh under its exclusive flock; when fn
// says to write, the ledger is persisted before the lock is released.
func (s *pushTaintState) locked(fn func(l *pushLedger) (write bool, err error)) error {
	path, err := s.filePath()
	if err != nil {
		return err
	}
	return config.WithFileLock(path, func() error {
		var l pushLedger
		data, err := os.ReadFile(path)
		switch {
		case os.IsNotExist(err):
			err = nil
		case err == nil:
			err = json.Unmarshal(data, &l)
		}
		if err != nil {
			err = fmt.Errorf("reading %s: %w", path, err)
			log.ErrorLog.Printf("push credentials are withheld from every host until %s can be read (it records which machines code the operator didn't place has run on): %v", path, err)
			return err
		}
		write, err := fn(&l)
		if err != nil || !write {
			return err
		}
		if l.Taints == nil {
			l.Taints = []pushTaint{}
		}
		out, err := json.Marshal(l)
		if err != nil {
			return err
		}
		return config.AtomicWriteFileRefusingLink(path, out, 0o600)
	})
}

// record adds the placement's identity as its own entry, durably, before
// returning; an identical entry for the same session is not repeated. An
// unproven identity is never recorded as such: it is recorded UNCONFIRMED, with
// what af knows of it, so it blocks licensing but matches no machine at grant.
func (s *pushTaintState) record(p session.Placement, id session.MachineIdentity, now time.Time) error {
	return s.recordAs(p, id, now, false)
}

// recordRestored is record for the restore pass: a placement an operator's reset
// already cleared is not imported again (Codex P2 on #6433).
func (s *pushTaintState) recordRestored(p session.Placement, id session.MachineIdentity, now time.Time) error {
	return s.recordAs(p, id, now, true)
}

func (s *pushTaintState) recordAs(p session.Placement, id session.MachineIdentity, now time.Time, restoring bool) error {
	unconfirmed := id.Unproven
	id.Unproven = ""
	if id.Empty() && unconfirmed == "" {
		return nil
	}
	target := p.Machine.Host
	if target == "" {
		target = p.Machine.SandboxSSH
	}
	entry := pushTaint{SessionID: p.SessionID, Title: p.Title, Why: p.Why, Identity: id, Since: now, Target: target, Unconfirmed: unconfirmed}
	return s.locked(func(l *pushLedger) (bool, error) {
		for _, t := range l.Taints {
			if samePlacement(t, entry) {
				return false, nil
			}
		}
		if restoring {
			for _, c := range l.Cleared {
				if samePlacement(c, entry) || (c.SessionID == entry.SessionID && strictlyShares(c.Identity, entry.Identity)) {
					return false, nil
				}
			}
		}
		entry.ID = taintID(p.SessionID, id, now)
		l.Taints = append(l.Taints, entry)
		return true, nil
	})
}

func samePlacement(a, b pushTaint) bool {
	return a.SessionID == b.SessionID && sameIdentity(a.Identity, b.Identity) && a.Unconfirmed == b.Unconfirmed && a.Target == b.Target
}

// strictlyShares is Shares on what both identities actually name.
func strictlyShares(a, b session.MachineIdentity) bool {
	a.Unproven, b.Unproven = "", ""
	return a.Shares(b)
}

func sameIdentity(a, b session.MachineIdentity) bool {
	return strings.Join(a.Names, ",") == strings.Join(b.Names, ",") && strings.Join(a.Addrs, ",") == strings.Join(b.Addrs, ",")
}

// matching is every taint that may be on machine id (MachineIdentity.Shares).
// An unconfirmed entry matches only what it names.
func (s *pushTaintState) matching(id session.MachineIdentity) ([]pushTaint, error) {
	var out []pushTaint
	err := s.locked(func(l *pushLedger) (bool, error) {
		for _, t := range l.Taints {
			if t.Identity.Shares(id) {
				out = append(out, t)
			}
		}
		return false, nil
	})
	return out, err
}

// unconfirmed is every entry af couldn't place on an identified machine.
func (s *pushTaintState) unconfirmed() ([]pushTaint, error) {
	var out []pushTaint
	err := s.locked(func(l *pushLedger) (bool, error) {
		for _, t := range l.Taints {
			if t.Unconfirmed != "" {
				out = append(out, t)
			}
		}
		return false, nil
	})
	return out, err
}

// onlyOn reports whether entry t is known to be on machine target alone: every
// address it recorded is one of target's, or, when it recorded none, a name
// matches. A reset of one machine clears nothing it can't place there.
func onlyOn(t pushTaint, target session.MachineIdentity) bool {
	if len(t.Identity.Addrs) > 0 {
		have := map[string]bool{}
		for _, a := range target.Addrs {
			have[a] = true
		}
		for _, a := range t.Identity.Addrs {
			if !have[a] {
				return false
			}
		}
		return true
	}
	names := session.MachineIdentity{Names: t.Identity.Names}
	return names.Shares(session.MachineIdentity{Names: target.Names})
}

// resetScope says which entries a reset clears: those only on one machine, one
// entry by id, or every entry.
type resetScope struct {
	machine *session.MachineIdentity
	entry   string
	all     bool
}

func (s *pushTaintState) reset(scope resetScope) ([]pushTaint, error) {
	var cleared []pushTaint
	err := s.locked(func(l *pushLedger) (bool, error) {
		var kept []pushTaint
		for _, t := range l.Taints {
			switch {
			case scope.all, scope.entry != "" && t.ID == scope.entry, scope.machine != nil && onlyOn(t, *scope.machine):
				cleared = append(cleared, t)
			default:
				kept = append(kept, t)
			}
		}
		if len(cleared) == 0 {
			return false, nil
		}
		l.Taints = kept
		l.Cleared = append(l.Cleared, cleared...)
		return true, nil
	})
	return cleared, err
}

// grantBlockers is what withholds a grant on machine id, in ONE ledger read:
// every taint that may be on it, and every unconfirmed entry, which can't be
// shown to be on another machine (so it withholds grants everywhere, however a
// licence arrived; a hand-edited config.toml skips refuseLicensingTainted). A
// ledger that can't be read withholds everything.
func (s *pushCredentialState) grantBlockers(id session.MachineIdentity) (taints, unconfirmed []pushTaint) {
	err := s.taints.locked(func(l *pushLedger) (bool, error) {
		for _, t := range l.Taints {
			switch {
			case t.Unconfirmed != "":
				unconfirmed = append(unconfirmed, t)
			case t.Identity.Shares(id):
				taints = append(taints, t)
			}
		}
		return false, nil
	})
	if err != nil {
		return []pushTaint{{ID: "-", SessionID: "-", Title: "(unreadable ledger)", Why: "the ledger of tainted machines can't be read: " + err.Error(), Since: time.Now()}}, nil
	}
	return taints, unconfirmed
}

// grantRefusal is the refusal grantBlockers earns, or nil.
func (m *Manager) grantRefusal(owner string, id session.MachineIdentity, when string) error {
	taints, unconfirmed := m.pushCreds.grantBlockers(id)
	if len(taints) > 0 {
		m.info().Printf("push credential: withheld from session %s%s: %s", owner, when, taints[0])
		return sandboxRefusal(refusePushHostTainted)
	}
	if len(unconfirmed) > 0 {
		ids := make([]string, 0, len(unconfirmed))
		for _, t := range unconfirmed {
			ids = append(ids, t.ID)
		}
		m.info().Printf("push credential: withheld from session %s%s: %s", owner, when, unconfirmed[0])
		return sandboxRefusal(fmt.Sprintf(refusePushUnconfirmedFmt, strings.Join(ids, " --entry ")))
	}
	return nil
}

// taintsFor is the taints on machine id, failing closed: a ledger that can't be
// read taints every machine.
func (s *pushCredentialState) taintsFor(id session.MachineIdentity) []pushTaint {
	taints, err := s.taints.matching(id)
	if err != nil {
		return []pushTaint{{ID: "-", SessionID: "-", Title: "(unreadable ledger)", Why: "the ledger of tainted machines can't be read: " + err.Error(), Since: time.Now()}}
	}
	sort.Slice(taints, func(i, j int) bool { return taints[i].Since.Before(taints[j].Since) })
	return taints
}

// RecordPlacement is session.PlacementRecorder for the daemon's sessions. While
// any host is licensed, a placement onto a machine af can't identify is refused
// here, at placement, rather than recorded as a taint on every machine.
func (c *sandboxCredentials) RecordPlacement(p session.Placement) error {
	if c == nil || c.manager == nil {
		return fmt.Errorf("no daemon to record the placement")
	}
	if p.SessionID == "" {
		p.SessionID = c.sessionID
	}
	id := p.Machine.Identity()
	if id.Unproven != "" {
		if len(pushLicensedMachines(c.manager.Config())) > 0 {
			return fmt.Errorf("af can't establish which machine it would run on, because %s, and a host is opted into push credentials, so it won't place code you didn't place there. Fix that and try again", id.Unproven)
		}
		log.WarningLog.Printf("session %q: af can't establish which machine it runs on (%s); recording what it knows of it", p.Title, id.Unproven)
	}
	return c.manager.pushCreds.taints.record(p, id, time.Now())
}

// recordRestoredPlacements taints the machine of every restored row the operator
// didn't place. Push credentials are answered only once every one of those
// records has been written; a failure leaves them withheld, and the next request
// tries again (pushTaintsRestored).
func (m *Manager) recordRestoredPlacements() {
	m.pushCreds.taints.restoreMu.Lock()
	defer m.pushCreds.taints.restoreMu.Unlock()
	if m.pushCreds.taints.restored.Load() {
		return
	}
	ok := true
	for _, inst := range m.trackedInstances() {
		machine, has := instanceRuntimeMachine(inst)
		if !has {
			continue
		}
		why := inst.PlacementWhy(machine)
		if why == "" {
			continue
		}
		p := session.Placement{SessionID: inst.ID, Title: inst.Title, Why: why, Machine: machine}
		if err := m.pushCreds.taints.recordRestored(p, machine.Identity(), time.Now()); err != nil {
			ok = false
			log.WarningLog.Printf("session %q: could not record the machine it runs on as tainted, so push credentials stay withheld: %v", inst.Title, err)
		}
	}
	if ok {
		m.pushCreds.taints.restored.Store(true)
	}
}

// pushTaintsRestored reports whether the restore pass has recorded every restored
// placement, retrying it once when it has not.
func (m *Manager) pushTaintsRestored() bool {
	if m.pushCreds.taints.restored.Load() {
		return true
	}
	m.recordRestoredPlacements()
	return m.pushCreds.taints.restored.Load()
}

// refuseLicensingTainted refuses a config write that would newly opt a tainted
// machine into push credentials, before anything is written: a listed host
// added or changed with push_credentials on, sandbox.push_credentials turned on,
// or sandbox.ssh re-pointed while it is on. Turning a licence off, and every
// other write, is never refused.
func (m *Manager) refuseLicensingTainted(req SetConfigValueRequest) error {
	cur := m.Config()
	if cur == nil {
		cur = config.DefaultConfig()
	}
	type target struct {
		name    string
		machine session.RuntimeMachine
	}
	var targets []target
	newlyLicensed := func(name string, e config.HostConfig) {
		if !e.PushCredentials {
			return
		}
		if c, ok := cur.Hosts[name]; ok && c.PushCredentials && c.Host == e.Host && c.User == e.User && c.Port == e.Port {
			return
		}
		targets = append(targets, target{name, session.HostMachine(e)})
	}
	if e := req.HostsEdit; e != nil && e.Op == config.HostsEditAdd && e.Host != nil {
		newlyLicensed(e.Name, *e.Host)
	}
	hookLicensed := false
	switch config.CanonicalConfigKey(strings.TrimSpace(req.Key)) {
	case "hosts":
		var hosts map[string]config.HostConfig
		if json.Unmarshal([]byte(req.Value), &hosts) == nil {
			for name, e := range hosts {
				newlyLicensed(name, e)
			}
		}
	case "sandbox.push_credentials":
		if on, _ := strconv.ParseBool(strings.TrimSpace(req.Value)); on && !cur.SandboxPushCredentials {
			targets = append(targets, target{sandboxTrustTarget, session.RuntimeMachine{SandboxSSH: cur.SandboxSSH}})
		}
	case "sandbox.ssh":
		if cur.SandboxPushCredentials && strings.TrimSpace(req.Value) != strings.TrimSpace(cur.SandboxSSH) {
			targets = append(targets, target{sandboxTrustTarget, session.RuntimeMachine{SandboxSSH: req.Value}})
		}
	case "hook_credentials.push":
		// Hook placements name no machine — a provision_cmd sandbox is made
		// for its session — so there is no per-machine arm here. What the
		// write newly licenses is every registered project's hook placements,
		// and the unconfirmed ledger withholds everywhere by design: a write
		// that turns the licence on while one exists gets the same refusal
		// (and the same clear instructions) a machine licence does (#8267
		// credential review, P3-2).
		if on, _ := strconv.ParseBool(strings.TrimSpace(req.Value)); on && !cur.HookCredentials.Push {
			hookLicensed = true
		}
	}
	if len(targets) == 0 && !hookLicensed {
		return nil
	}
	// licensed names what the refused write was opting in, for the messages.
	licensed := "every project's provision_cmd hook sandboxes"
	if len(targets) > 0 {
		licensed = targets[0].name
	}
	for _, t := range targets {
		if taints := m.pushCreds.taintsFor(t.machine.Identity()); len(taints) > 0 {
			return fmt.Errorf("refusing to opt %s into push credentials: %s. Recreate or wipe that host's users, then run `af hosts reset-trust %s` and try again", t.name, taints[0], t.name)
		}
	}
	// An entry af couldn't place on an identified machine can't be shown to be
	// another machine than any of these: none is licensed while one exists.
	thin, err := m.pushCreds.taints.unconfirmed()
	if err != nil {
		return fmt.Errorf("refusing to opt %s into push credentials: the ledger of tainted machines can't be read: %w", licensed, err)
	}
	if len(thin) > 0 {
		ids := make([]string, 0, len(thin))
		for _, t := range thin {
			ids = append(ids, t.ID)
		}
		return fmt.Errorf("refusing to opt %s into push credentials: %s. Once you have recreated or wiped the users of the machine it ran on, clear it with `af hosts reset-trust --entry %s`",
			licensed, thin[0], strings.Join(ids, " --entry "))
	}
	return nil
}

// ResetPushTrustRequest names what the operator recreated or wiped: a listed
// host's machine (or "sandbox.ssh" for the free-form target), one ledger entry
// by its id, or All.
type ResetPushTrustRequest struct {
	Host  string `json:"host,omitempty"`
	Entry string `json:"entry,omitempty"`
	All   bool   `json:"all,omitempty"`
}

// PushTaintReport is one cleared taint.
type PushTaintReport struct {
	ID        string                  `json:"id"`
	SessionID string                  `json:"session_id"`
	Title     string                  `json:"title,omitempty"`
	Why       string                  `json:"why"`
	Since     time.Time               `json:"since"`
	Identity  session.MachineIdentity `json:"identity"`
}

// ResetPushTrustResponse is the machine identity reset (for a host) and the
// taints cleared.
type ResetPushTrustResponse struct {
	Identity session.MachineIdentity `json:"identity"`
	Cleared  []PushTaintReport       `json:"cleared"`
}

// ResetPushTrust clears the taints known to be only on one host's machine, one
// entry, or, with All, every taint. It is the operator's attestation that the
// host's users were recreated or wiped.
func (s *controlServer) ResetPushTrust(req ResetPushTrustRequest, resp *ResetPushTrustResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	scope := resetScope{all: req.All, entry: strings.TrimSpace(req.Entry)}
	name := strings.TrimSpace(req.Host)
	if n := btoi(scope.all) + btoi(scope.entry != "") + btoi(name != ""); n != 1 {
		return fmt.Errorf("name exactly one of a host, an entry, or all")
	}
	if name != "" {
		cfg := s.manager.Config()
		if cfg == nil {
			return fmt.Errorf("cannot read the host list")
		}
		var target session.RuntimeMachine
		if name == sandboxTrustTarget {
			if strings.TrimSpace(cfg.SandboxSSH) == "" {
				return fmt.Errorf("sandbox.ssh is not set")
			}
			target = session.RuntimeMachine{SandboxSSH: cfg.SandboxSSH}
		} else {
			if err := config.ValidateHostPick(cfg.Hosts, name); err != nil {
				return err
			}
			target = session.HostMachine(cfg.Hosts[name])
		}
		id := target.Identity()
		if id.Unproven != "" {
			return fmt.Errorf("af can't establish which machine %s is (%s), so it can't tell which taints are on it; clear them one at a time with --entry (`af hosts check` lists their ids)", name, id.Unproven)
		}
		scope.machine = &id
		resp.Identity = id
	}
	cleared, err := s.manager.pushCreds.taints.reset(scope)
	if err != nil {
		return err
	}
	resp.Cleared = []PushTaintReport{}
	for _, t := range cleared {
		resp.Cleared = append(resp.Cleared, PushTaintReport{ID: t.ID, SessionID: t.SessionID, Title: t.Title, Why: t.Why, Since: t.Since, Identity: t.Identity})
	}
	s.manager.info().Printf("push credentials: the operator reset trust (host %q, entry %q, all=%v), clearing %d taint(s)", name, scope.entry, scope.all, len(cleared))
	return nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ResetPushTrust asks the daemon to clear taints (`af hosts reset-trust`).
func ResetPushTrust(req ResetPushTrustRequest) (ResetPushTrustResponse, error) {
	var resp ResetPushTrustResponse
	if err := callDaemon("ResetPushTrust", req, &resp); err != nil {
		return ResetPushTrustResponse{}, err
	}
	return resp, nil
}

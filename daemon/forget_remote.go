package daemon

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// The off-box half of --forget-record (#8339): what af cleans up on THIS machine
// when it drops the record of a sandbox it cannot reach, and what it writes down
// about the remote state it cannot check.

// forgottenPinAdmissionWait bounds the wait for the create barrier. The orphan
// sweep can hold it for a while; a pin left behind is `af doctor --fix`'s to
// collect, so the operator does not wait for it.
const forgottenPinAdmissionWait = 10 * time.Second

// forgottenRuntime is what forgetSessionRecordDrop must read BEFORE the record
// goes: the pin's identity then is what proves nobody claimed the slug since.
type forgottenRuntime struct {
	remote session.ForgottenRemote
	pin    *session.ForgottenHostPin
	pinErr error
}

// readForgottenRuntime returns nil for a row whose runtime is on this machine.
func readForgottenRuntime(data session.InstanceData) *forgottenRuntime {
	remote, offBox := session.ForgottenRemoteState(data)
	if !offBox {
		return nil
	}
	pin, err := session.ForgottenHostPinFor(data)
	return &forgottenRuntime{remote: remote, pin: pin, pinErr: err}
}

// releaseForgottenRuntime cleans af's local bookkeeping for a forgotten off-box
// row and logs the remote identity durably. It runs after the record is gone and
// the row is untracked, so nothing here can fail the forget. The session's
// staging directory was already removed with the record (deleteSessionRecord).
func (m *Manager) releaseForgottenRuntime(title, targetID string, instance *session.Instance, rt *forgottenRuntime) {
	if rt == nil {
		return
	}
	if targetID != "" {
		m.sandboxTokens.revoke(targetID)
	}
	if instance != nil {
		instance.ReleaseForgottenRuntime()
	}
	m.warn().Printf("forget-record of session %q (stable id %s): af did not verify or remove anything on the remote side: %s. Close that sandbox through its provider if it still exists",
		title, targetID, rt.remote)
	switch err := m.removeForgottenPin(rt); {
	case err != nil:
		m.warn().Printf("forget-record of session %q left its pinned host key in place: %v. `af doctor` reports it once no session needs it", title, err)
	case rt.pin != nil:
		m.info().Printf("forget-record of session %q removed its pinned host key %s", title, rt.pin.Dir)
	}
}

// removeForgottenPin removes hook-hosts/<slug> when the forgotten record owned it
// and no remaining session can need it. Slugs are not unique across projects, so
// ownership is asked of every record on disk and every session in memory; an
// inventory that cannot be read in full proves nothing and spares the pin.
func (m *Manager) removeForgottenPin(rt *forgottenRuntime) error {
	if rt.pinErr != nil || rt.pin == nil {
		return rt.pinErr
	}
	// No create can publish itself while this is held, so a session that is about
	// to write this pin is either visible below or has not started.
	if ok, _ := lockWithin(&m.createSweepMu, forgottenPinAdmissionWait); !ok {
		return fmt.Errorf("another create or sweep is running")
	}
	defer m.createSweepMu.Unlock()
	owner, err := m.hookHostSlugOwner(rt.pin.Slug)
	if err != nil {
		return err
	}
	if owner != "" {
		return fmt.Errorf("session %q uses the same slug", owner)
	}
	return rt.pin.Remove()
}

// hookHostSlugOwner names a session that may need the pin under slug, "" when
// none does.
func (m *Manager) hookHostSlugOwner(slug string) (string, error) {
	all, unreadable, err := config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return "", fmt.Errorf("the session inventory could not be read: %w", err)
	}
	if len(unreadable) > 0 {
		return "", fmt.Errorf("the session inventory is incomplete: %s", config.DescribeRepoInstancesSkips(unreadable))
	}
	var rows []session.InstanceData
	for rid, raw := range all {
		var data []session.InstanceData
		if err := json.Unmarshal(raw, &data); err != nil {
			return "", fmt.Errorf("the session inventory is incomplete: project %s does not parse: %w", rid, err)
		}
		rows = append(rows, data...)
	}
	m.mu.Lock()
	tracked := make([]*session.Instance, 0, len(m.instances))
	for _, inst := range m.instances {
		tracked = append(tracked, inst)
	}
	for _, pending := range m.pendingCreates {
		rows = append(rows, pending)
	}
	m.mu.Unlock()
	for _, inst := range tracked {
		rows = append(rows, inst.ToInstanceData())
	}
	for _, row := range rows {
		if slices.Contains(session.HookHostSlugs(row), slug) {
			return row.Title, nil
		}
	}
	return "", nil
}

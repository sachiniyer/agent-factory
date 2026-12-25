package task

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/sachiniyer/agent-factory/config"
)

// The explicit-prompt repair (#8685 review, P2).
//
// v1.0.388–v1.0.392 (#8660) stored an explicit `--deliver prompt` — and the
// TUI and web forms' "Type into the session" — as "", the same value as no
// choice. That was harmless while "" meant typing. Under this version "" is
// the mail default, so those tasks would start being mailed on upgrade.
//
// Part of it is provable from the store's own audit trail. In those releases
// deliver could only be "" or "mail", and the trail names "deliver" on every
// update that moved it. A task whose deliver is "" today and whose trail holds
// a person's update to deliver was switched from mail back to typing by that
// person: it is set to "prompt", with a daemon-upgrade entry. A prompt chosen
// at add time left no trace and cannot be recovered; the release note tells
// those users to set it again.
//
// It runs once per AF home, at the first store operation of this version, and
// records that with a marker beside tasks.json. Once, because from here on ""
// with a deliver change in the trail is a person choosing the default on
// purpose (`--deliver ""`), and must stay "". A marker rather than a schema
// bump, because older af refuses a newer schema_version, and a downgrade must
// keep reading tasks.json.

// deliverRepairMarkerSuffix names the marker file: tasks.json + suffix.
const deliverRepairMarkerSuffix = ".deliver-prompt-repaired"

// deliverRepairDone remembers the paths this process already repaired or
// found marked, so the store's hot path pays one map lookup, not a stat.
var deliverRepairDone sync.Map

// repairExplicitPromptChoices applies the one-time repair to the store at
// path. The caller has migrated the schema and holds no tasks lock.
func repairExplicitPromptChoices(path string) error {
	if _, done := deliverRepairDone.Load(path); done {
		return nil
	}
	marker := path + deliverRepairMarkerSuffix
	if _, err := os.Stat(marker); err == nil {
		deliverRepairDone.Store(path, true)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to read %s: %w", marker, err)
	}
	err := config.WithFileLock(path, func() error {
		// Re-checked under the lock: another af process may have just done it.
		if _, err := os.Stat(marker); err == nil {
			return nil
		}
		tasks, err := loadTasksLocked(path)
		if err != nil {
			return err
		}
		changed := false
		for i := range tasks {
			if CanonicalDeliver(tasks[i].Deliver) != "" || !personMovedDeliver(tasks[i].Audit) {
				continue
			}
			tasks[i].Deliver = DeliverPrompt
			appendAudit(&tasks[i], ActorDaemonUpgrade, AuditUpdated, []string{"deliver"}, nowFn())
			changed = true
		}
		if changed {
			if err := saveTasks(tasks); err != nil {
				return err
			}
		}
		return os.WriteFile(marker, []byte("af set deliver to prompt where a person had switched a task from mail back to typing (#8685). Delete this file only to run that repair again.\n"), 0o644)
	})
	if err != nil {
		return fmt.Errorf("failed to repair explicit deliver choices: %w", err)
	}
	deliverRepairDone.Store(path, true)
	return nil
}

// personMovedDeliver reports whether the trail holds an update to deliver
// that a surface made, not one the daemon made on its own behalf (a
// canonicalization such as "Mail" → "mail").
func personMovedDeliver(trail []AuditEntry) bool {
	for _, e := range trail {
		if e.Action == AuditUpdated && e.Actor != ActorDaemonUpgrade && slices.Contains(e.Fields, "deliver") {
			return true
		}
	}
	return false
}

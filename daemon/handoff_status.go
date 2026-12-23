package daemon

import (
	"cmp"
	"fmt"
	"sort"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/internal/printsafety"
)

// HandoffStatus serves `af accounts handoff status` (#6776 slice 5): the
// durable rails record plus the two answers only the daemon knows — the
// resolved global mode and whether the engine is actually observing.
//
// The state file load FAILS CLOSED: a corrupt rails file is itself the
// answer an operator runs status to discover, so an unreadable file errors
// rather than rendering an authoritative-looking empty status. Like
// QuotaReport it is deliberately not gated on requireManagerReady — the file
// answers truthfully while the daemon warms.
func (s *controlServer) HandoffStatus(_ HandoffStatusRequest, resp *HandoffStatusResponse) error {
	store, err := handoff.DefaultStore()
	if err != nil {
		return err
	}
	state, err := store.Load()
	if err != nil {
		return err
	}
	railsStore, err := handoff.DefaultRailsStore()
	if err != nil {
		return err
	}
	rails, err := railsStore.Load()
	if err != nil {
		return err
	}
	if s.manager != nil {
		resp.Engaged = s.manager.handoffActive.Load()
	}
	if load, err := config.LoadConfigReadOnly(); err != nil {
		// A mode of "off" here would be a guess — and "off" reads as safe.
		resp.ModeUnknown = true
		resp.Warnings = append(resp.Warnings,
			"the global config could not be read, so the resolved account_handoff.mode is unknown")
	} else if load.Config != nil {
		// Status reports the policy the ENGINE actually resolved (#6776
		// review): the global file is only the fallback — a personal-project
		// opt-in is what engaged the mover, and reporting the global table
		// while the engine observes under a project table would lie about
		// both the mode and the limits the records are counted against.
		policy := load.Config.AccountHandoff
		if s.manager != nil {
			policy = s.manager.resolvedHandoffPolicy()
			if policy.Mode == "" {
				policy = load.Config.AccountHandoff
			}
		}
		resp.Mode = policy.Mode
		resp.MaxMoves = policy.MaxMoves
		resp.MaxMovesWindow = policy.MaxMovesWindow
		resp.RefusedBackoff = policy.RefusedBackoff
		resp.OnFailure = policy.OnFailure
	}
	if state.Halted != nil {
		resp.Halted = true
		resp.HaltReason = printsafety.Field(state.Halted.Reason)
		resp.HaltSession = printsafety.Field(cmp.Or(state.Halted.Title, state.Halted.SessionKey))
		at := state.Halted.At
		resp.HaltAt = &at
	}
	if rails.ReportsHeld != nil {
		since := rails.ReportsHeld.Since
		resp.ReportsHeldSince = &since
	}
	// Session keys are stable identities, not titles (R13): the title is
	// attached only as a label for sessions the manager still tracks, and a
	// record whose session is gone still prints under its key.
	titles := s.sessionTitles()
	now := nowFunc()
	// Only LIVE backoffs print (#6776 review): an expired entry is dead
	// history the next prune retires — showing it would report a deferral
	// the engine no longer honors.
	for key, until := range rails.RefusedUntil {
		if !until.After(now) {
			continue
		}
		resp.Backoffs = append(resp.Backoffs, HandoffBackoffEntry{
			SessionKey: printsafety.Field(key), Title: printsafety.Field(titles[key]), Until: until,
		})
	}
	sort.Slice(resp.Backoffs, func(i, j int) bool {
		if !resp.Backoffs[i].Until.Equal(resp.Backoffs[j].Until) {
			return resp.Backoffs[i].Until.Before(resp.Backoffs[j].Until)
		}
		return resp.Backoffs[i].SessionKey < resp.Backoffs[j].SessionKey
	})
	for _, mv := range rails.RecentMoves {
		resp.RecentMoves = append(resp.RecentMoves, HandoffMoveEntry{
			SessionKey: printsafety.Field(mv.SessionKey), Title: printsafety.Field(titles[mv.SessionKey]),
			Agent: printsafety.Field(mv.Agent), Account: printsafety.Field(mv.Account), At: mv.At,
		})
	}
	sort.Slice(resp.RecentMoves, func(i, j int) bool {
		if !resp.RecentMoves[i].At.Equal(resp.RecentMoves[j].At) {
			return resp.RecentMoves[i].At.Before(resp.RecentMoves[j].At)
		}
		return resp.RecentMoves[i].SessionKey < resp.RecentMoves[j].SessionKey
	})
	for path, marker := range rails.UnrecordedCarries {
		resp.Quarantine = append(resp.Quarantine, HandoffQuarantineEntry{
			Path: printsafety.Field(path), Covered: marker.Covered, At: marker.At,
		})
	}
	for dir, q := range rails.QuarantinedAccounts {
		resp.Quarantine = append(resp.Quarantine, HandoffQuarantineEntry{
			Path: printsafety.Field(dir), Account: true, At: q.At,
		})
	}
	sort.Slice(resp.Quarantine, func(i, j int) bool {
		a, b := resp.Quarantine[i], resp.Quarantine[j]
		if a.Account != b.Account {
			return !a.Account
		}
		return a.Path < b.Path
	})
	return nil
}

// sessionTitles maps every tracked stable session identity to its display
// title, so status output can label records without ever keying on titles.
func (s *controlServer) sessionTitles() map[string]string {
	titles := map[string]string{}
	if s.manager == nil {
		return titles
	}
	s.manager.mu.Lock()
	defer s.manager.mu.Unlock()
	for key, inst := range s.manager.instances {
		repoID, _ := splitDaemonInstanceKey(key)
		if repoID == "" {
			continue
		}
		titles[stableSessionKey(repoID, inst)] = inst.Title
	}
	return titles
}

// HandoffReset serves `af accounts handoff reset` (#6776 slice 5): clear the
// ONE record the operator named — the durable halt, the refusal backoffs,
// the recent-move ledger, or the carry quarantine — and nothing else.
// Named-record grammar is the safety property: the rails protect each other
// from an impatient reset, so
// clearing a halt can never silently take the switch-loop history with it.
//
// It mutates durable state, so it passes the upgrade-probation admission
// gate; the file itself still fails closed on corruption — reset never
// rebuilds over a file it cannot read.
func (s *controlServer) HandoffReset(req HandoffResetRequest, resp *HandoffResetResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	if req.Path != "" && req.Record != "quarantine" {
		return fmt.Errorf(`--path scopes only record "quarantine"`)
	}
	switch req.Record {
	case "quarantine":
		if req.SessionKey != "" {
			return fmt.Errorf(`record "quarantine" is per file or account home — scope it with --path, not --session`)
		}
		store, err := handoff.DefaultRailsStore()
		if err != nil {
			return err
		}
		n, err := store.ClearQuarantine(req.Path)
		if err != nil {
			return err
		}
		resp.Changed = n > 0
		path := printsafety.Field(req.Path)
		switch {
		case n == 0 && path != "":
			resp.Summary = fmt.Sprintf("no quarantine was recorded for %q", path)
		case n == 0:
			resp.Summary = "no quarantine was recorded"
		case path != "":
			resp.Summary = fmt.Sprintf("cleared the quarantine of %q — its usage readings count as that account's own again", path)
		default:
			resp.Summary = fmt.Sprintf("cleared %d quarantine %s — those usage readings count as their accounts' own again",
				n, plural(n, "record", "records"))
		}
	case "halt":
		if req.SessionKey != "" {
			return fmt.Errorf(`record "halt" is mover-level — it takes no session scope`)
		}
		store, err := handoff.DefaultStore()
		if err != nil {
			return err
		}
		cleared, err := store.ClearHalt()
		if err != nil {
			return err
		}
		if cleared == nil {
			resp.Summary = "no halt was recorded"
			return nil
		}
		resp.Changed = true
		resp.Summary = fmt.Sprintf("cleared halt %q recorded at %s — automatic handoff moves may proceed again",
			printsafety.Field(cleared.Reason), cleared.At.Format(time.RFC3339))
	case "backoff", "moves":
		store, err := handoff.DefaultRailsStore()
		if err != nil {
			return err
		}
		var n int
		if req.Record == "backoff" {
			n, err = store.ClearRefused(req.SessionKey)
		} else {
			n, err = store.ClearMoves(req.SessionKey)
		}
		if err != nil {
			return err
		}
		resp.Changed = n > 0
		key := printsafety.Field(req.SessionKey)
		switch {
		case n == 0 && key != "":
			resp.Summary = fmt.Sprintf("no %s entries were recorded for session %q", req.Record, key)
		case n == 0:
			resp.Summary = fmt.Sprintf("no %s entries were recorded", req.Record)
		case key != "":
			resp.Summary = fmt.Sprintf("cleared %d %s %s for session %q",
				n, req.Record, plural(n, "entry", "entries"), key)
		default:
			resp.Summary = fmt.Sprintf("cleared %d %s %s", n, req.Record, plural(n, "entry", "entries"))
		}
	default:
		if req.Record == "" {
			return fmt.Errorf(`reset needs the record to clear — one of: halt, backoff, moves, quarantine`)
		}
		return fmt.Errorf(`unknown record %q — name one of: halt, backoff, moves, quarantine`, req.Record)
	}
	return nil
}

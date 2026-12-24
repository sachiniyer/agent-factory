package quotaobs

import (
	"cmp"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/rateindex"
	"github.com/sachiniyer/agent-factory/quota"
)

// collectAccountEvidence fills the per-account section of the result: each
// registered codex account's newest rate_limits claim, plus the mover line
// (configured mode and any recorded halt).
//
// It is key-gated on the auto-handoff machinery being engaged — an enabled
// [account_handoff] mode in the global config, OR a REAL MOVER RECORD the
// machinery already wrote: a halt or held reports (#6776 review). With
// neither, it does nothing: a mode of "off" — absent table, materialized
// default, or written out by hand — stays byte-identical to before the
// feature existed ("absent table ≡ off ≡ today"). Ordinary operator swaps
// leave watermarks, move credits and refusal entries behind as a matter of
// course; those records must never opt a mode-off surface in, or every
// carry would enrol its home in a feature it never enabled. A halt or held
// report still engages after the mode returns to "off" — a halted mover is
// never silent (R16). An UNREADABLE file engages too: corrupt durable state
// is itself the evidence this surface exists to show.
//
// Every read failure degrades honestly rather than hiding: an unreadable
// account list or record file is reported through the Result's warning
// fields instead of being presented as an empty or healthy section.
func collectAccountEvidence(result *Result) {
	mode := config.AccountHandoffModeOff
	enabled := false
	// LoadConfigReadOnly, not LoadConfig: `af quota` and the QuotaReport RPC
	// are read-only, while LoadConfig materializes a default config.toml —
	// and converts a legacy config.json — on a home that has neither. A
	// missing config resolves to in-memory defaults whose [account_handoff]
	// mode is "off": the same answer, without a read-only command writing.
	if load, err := config.LoadConfigReadOnly(); err != nil {
		result.ConfigUnreadable = true
	} else if load.Config != nil {
		mode = load.Config.AccountHandoff.Mode
		enabled = load.Config.AccountHandoffEnabled()
	}

	var state handoff.State
	var rails handoff.Rails
	var stateErr, railsErr error
	store, storeErr := handoff.DefaultStore()
	railsStore, railsStoreErr := handoff.DefaultRailsStore()
	switch {
	case storeErr == nil && railsStoreErr == nil:
		// One consistent pair of reads — a carry committing mid-collect
		// can only over-exclude claims, never pair a retired quarantine
		// with the watermark it superseded (#6776 review).
		var snap handoff.Snapshot
		snap, stateErr, railsErr = handoff.LoadSnapshot(store, railsStore)
		state, rails = snap.State, snap.Rails
	case storeErr == nil:
		state, stateErr = store.Load()
	case railsStoreErr == nil:
		rails, railsErr = railsStore.Load()
	}

	// Only the durable records that mean "the mover acted" — a halt or held
	// reports — engage a mode-off surface. Watermarks, move credits, and
	// refusal backoffs accrete from ordinary operation and a recorded state
	// file can outlive the mode that wrote it; neither must opt the home in
	// (#6776 review). A file that will not decode IS evidence either way.
	recorded := stateErr != nil || railsErr != nil ||
		state.Halted != nil || rails.ReportsHeld != nil
	if !enabled && !recorded {
		// ConfigUnreadable (if set) still warns: an unreadable config does
		// not establish that handoff is disabled, and hiding that failure
		// would silently omit a section the operator may have enabled.
		return
	}

	mover := &quota.MoverStatus{Mode: mode}
	if result.ConfigUnreadable {
		// The configured mode is unknowable — "mover: off" would be a guess.
		mover.Mode = ""
		mover.ModeUnknown = true
	}
	unreadable := stateErr != nil || railsErr != nil
	if unreadable {
		mover.StateUnreadable = true
		result.HandoffUnreadable = true
	} else if state.Halted != nil {
		mover.Halted = true
		mover.HaltReason = state.Halted.Reason
		mover.HaltSession = cmp.Or(state.Halted.Title, state.Halted.SessionKey)
		mover.HaltAt = state.Halted.At
	}
	if rails.ReportsHeld != nil {
		mover.ReportsHeldSince = rails.ReportsHeld.Since
	}
	result.Mover = mover

	home, err := config.GetConfigDir()
	if err != nil {
		result.AccountsUnreadable = true
		return
	}
	names, err := agentaccount.List(home, "codex")
	if err != nil {
		result.AccountsUnreadable = true
		return
	}

	// The watermarks the indexer honors merge recorded carried prefixes
	// with the unrecorded-carry quarantine — a carried file whose watermark
	// never landed counts as fully poisoned (#6776 review).
	snap := handoff.Snapshot{State: state, Rails: rails}
	carried := snap.EffectiveCarriedPrefixes()
	indexer := rateindex.New()
	for _, name := range names {
		dir, err := agentaccount.Dir(home, "codex", name)
		if err != nil {
			// Unreachable for a name List just produced (it validates each
			// one); kept so a future caller's contract change cannot turn a
			// bad name into a panic or a silently wrong path.
			result.AccountsUnreadable = true
			continue
		}
		var reading rateindex.AccountReading
		if snap.AccountUntrusted(dir) {
			// The account's carry quarantine overflowed — the home cannot
			// name which rollout is poison, so NO claim from it may free a
			// wall and the read is skipped (#6852 review: the cap fails
			// closed, never evicts).
			reading = rateindex.AccountReading{Status: rateindex.StatusUnknown, Reason: "account quarantined"}
		} else {
			reading = indexer.Refresh(dir, rateindex.Options{CarriedPrefixes: carried})
		}
		result.Accounts = append(result.Accounts,
			accountFromReading(name, reading, stateErr == nil && railsErr == nil))
	}
}

// accountFromReading projects an indexer verdict onto the report's account
// row. The indexer's own vocabulary (observed/unknown/none) maps one-for-one;
// the render-side wording lives in quota.AccountObservation.String.
//
// watermarksKnown is false when the state file would not decode, leaving the
// carried-prefix map unknown. An "observed" reading may then be a claim inside
// a carried prefix — the source account's numbers wearing the target's name —
// so it degrades to unknown rather than presenting a poisoned percentage.
// StatusNone is still honest: a watermark can only SHRINK the eligible region,
// so "no claim anywhere" cannot become "claim" by knowing the watermark.
// StatusUnknown keeps its own reason.
func accountFromReading(name string, reading rateindex.AccountReading, watermarksKnown bool) quota.ObservedAccount {
	out := quota.ObservedAccount{Agent: "codex", Name: name}
	switch reading.Status {
	case rateindex.StatusObserved:
		out.Observation = quota.AccountObservationObserved
		out.Reading = reading.Reading
		if !watermarksKnown {
			out.Observation = quota.AccountObservationUnknown
			out.Reading = quota.UsageReading{}
			out.Reason = "watermarks unreadable"
		}
	case rateindex.StatusUnknown:
		out.Observation = quota.AccountObservationUnknown
		out.Reason = reading.Reason
	default:
		out.Observation = quota.AccountObservationNone
	}
	return out
}

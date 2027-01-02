package daemon

import (
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// A stored limit with no reset time (#8880). Nothing but a usage reading
// retires one, and only codex writes such a reading, so without a bound a
// claude or devin account would stay out of every choice for good. Two rules
// keep the bound small; a session parked on the account right now is current
// evidence under both and still counts.

// untimedAccountLimitTTL is how long a stored limit with no reset time keeps
// its account out of automatic choice after the sighting that recorded it
// (ObservedAt). A parked session re-reading the same message does not renew
// it; that session holds the account through the live wall instead, and once
// it leaves, the record may already be a day old. If the account
// is in fact still limited, the moved session meets the limit again and
// records it afresh, so a wrong guess costs one move a day.
const untimedAccountLimitTTL = 24 * time.Hour

// untimedAccountLimitAged reports whether observation is a stored limit with
// no reset time recorded at least untimedAccountLimitTTL ago. A row with no
// sighting time cannot be dated and keeps its old behavior.
func untimedAccountLimitAged(observation session.AccountLimitObservationData, now time.Time) bool {
	return observation.ResetAt.IsZero() && !observation.ObservedAt.IsZero() &&
		!now.Before(observation.ObservedAt.Add(untimedAccountLimitTTL))
}

// storedLimitHolds reports whether a stored (not live) limit may hold an
// account out of the choice being made. A handoff the user asks for is not
// held by one with no reset time, the same rule retry-limit follows (#8879).
func storedLimitHolds(observation session.AccountLimitObservationData, userRequested bool) bool {
	return !userRequested || !observation.ResetAt.IsZero()
}

// limitedAccountsForSwap lists the accounts automatic choice must skip.
func (m *Manager) limitedAccountsForSwap(agent string, loadEvidence accountLimitEvidenceLoader) ([]string, error) {
	return m.limitedAccounts(agent, loadEvidence, false)
}

// limitedAccountsForUserHandoff lists the accounts a handoff the user asks for
// must refuse.
func (m *Manager) limitedAccountsForUserHandoff(agent string, loadEvidence accountLimitEvidenceLoader) ([]string, error) {
	return m.limitedAccounts(agent, loadEvidence, true)
}

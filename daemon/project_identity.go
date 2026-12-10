package daemon

import (
	"context"
	"errors"
	stdlog "log"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

// Durable project identity backfill (#3530), kept when the root agent it rode
// in on was removed (#8247). A project record written before Project.RepoID
// existed carries no repository identity until its recorded root resolves at a
// daemon start — and until the identity is written down, a missing or moved
// path can only be matched provisionally, which is what strands sessions and
// personal config layers keyed under the real identity. This pass is what
// persists the verified identity; nothing else writes it.

// Backoff between owed-write retries on the poll loop: the shared
// ensure-cadence curve — base doubles per consecutive failure up to the max,
// so a permanently wedged registry costs one attempt every 5 minutes, never
// per-tick.
const (
	projectIdentityBackoffBase = 10 * time.Second
	projectIdentityBackoffMax  = 5 * time.Minute
)

func projectIdentityBackoffFor(consecutiveFailures int) time.Duration {
	backoff := projectIdentityBackoffMax
	// Guard the shift: past ~16 doublings the exponential form has no meaning
	// (it would overshoot the max anyway) — clamp to the max instead.
	if shift := consecutiveFailures - 1; shift >= 0 && shift < 16 {
		if b := projectIdentityBackoffBase << shift; b < backoff {
			backoff = b
		}
	}
	return backoff
}

// logRegistryRecordProblems reports the non-fatal registry issues a listing
// can carry — a record the registry can list but not read, and stray files
// that are not records.
func logRegistryRecordProblems(warn *stdlog.Logger, failures []config.ProjectRecordFailure, strays []string) {
	for _, failure := range failures {
		warn.Printf("project identity: project registry record %s cannot be read; only that project is affected — its identity backfill and personal config layer are unreachable until the record is repaired (or removed) and the daemon restarts: %v", failure.DirectoryID, failure.Err)
	}
	if len(strays) > 0 {
		warn.Printf("project identity: project registry contains %d non-record file(s) (%s); they affect nothing and can be removed", len(strays), strings.Join(strays, ", "))
	}
}

// projectRepoProbeBudget bounds every repository resolution this pass runs.
// BOUNDED, on the same contract the poll goroutine's probes carry (#3782 item
// 2): a registered checkout on a stalled mount must not hold daemon start —
// the entry is latched as owed and retried on the backoff cadence instead.
var projectRepoProbeBudget = 2 * time.Second

// projectRootRepoFromPath resolves one registered project's recorded root under
// a caller-provided ctx. A var so tests can substitute the probe.
var projectRootRepoFromPath = config.RepoFromPathContext

// resolveProjectRoot resolves one recorded project root, bounded. The ctx it
// hands back is the probe's — the checkout-marker verification in
// config.ResolveRegisteredProjectRepo budgets itself against it.
func resolveProjectRoot(root string) (*config.RepoContext, context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(context.Background(), projectRepoProbeBudget)
	repo, err := projectRootRepoFromPath(ctx, root)
	return repo, ctx, cancel, err
}

// identityWriteFence supplies the predicate ReconcileProjectRepoID re-asks
// under the registry lock. Nil means "nothing can be holding an identity",
// which is true only of the boot pass: the daemon is not serving yet, so no
// delete exists to fence one. Every RUNTIME caller — the owed-write retry —
// must pass the manager's, or a write can land while a delete holds the
// identity.
type identityWriteFence func(from, to string) func() bool

// identityWriteWanted adapts an identityWriteFence for one identity, and treats
// a nil fence as "wanted" — the boot case, where nothing can hold one.
func identityWriteWanted(fence identityWriteFence, repoID string) func() bool {
	if fence == nil {
		return nil
	}
	return fence(repoID, repoID)
}

// projectIdentityOwedEntry latches a durable identity write the pass proved
// but could not persist. The proof rides with the entry so a retry re-does
// only the WRITE — an unproven entry (the marker read failed, not the write,
// or the path probe itself never answered) re-establishes the proof first. An
// unproven entry may carry an empty repoID: a probe that timed out named no
// candidate at all, and the retry derives it fresh from the re-proof.
type projectIdentityOwedEntry struct {
	repoID string
	proven bool
}

// reconcileProjectIdentities is the startup pass: for every registered project
// whose record predates repo_id and whose recorded root resolves, verify the
// checkout is that project's own and persist the identity. What it returns is
// the work that still needs a retry — written into the Manager's owed latch.
//
// Boot calls it with a nil fence (nothing is serving, so no delete can hold an
// identity); the listing order and the per-record failure policy mirror the
// registry's own: an enumeration failure is logged and the whole pass defers to
// the retry, a record the registry can list but not read is named and skipped.
func reconcileProjectIdentities(warn, errs *stdlog.Logger, fence identityWriteFence) map[string]projectIdentityOwedEntry {
	owed := map[string]projectIdentityOwedEntry{}
	projects, failures, strays, _, err := config.ListProjectsDetailed()
	if err != nil {
		if dir, dirErr := config.ProjectRegistryDir(); dirErr == nil {
			errs.Printf("project identity: cannot enumerate the project registry (%s); the repo_id backfill defers to the retry cadence: %v", dir, err)
		} else {
			errs.Printf("project identity: cannot enumerate the project registry; the repo_id backfill defers to the retry cadence: %v", err)
		}
		// The registry could not be listed at all: every record is owed, so the
		// retry must look — a sentinel entry keeps the latch non-empty without
		// inventing a project id.
		owed[""] = projectIdentityOwedEntry{}
		return owed
	}
	logRegistryRecordProblems(warn, failures, strays)
	for _, p := range projects {
		repo, probeCtx, cancelProbe, repoErr := resolveProjectRoot(p.Root)
		if repoErr != nil {
			if cancelProbe != nil {
				cancelProbe()
			}
			// A failed probe on a legacy record is unfinished work, not a
			// verdict: an absent mount or a stalled fs answers nothing, and a
			// record that predates repo_id still owes an identity. Latched
			// UNPROVEN with no candidate — the probe never named one — so the
			// retry re-resolves and re-proves from scratch; dropping it here
			// means the path coming back never backfills, and a checkout that
			// later goes away matches only provisionally — the stranding this
			// pass exists to prevent (#8250 review).
			if p.RepoID == "" {
				owed[p.ID] = projectIdentityOwedEntry{}
				warn.Printf("project identity: project %s's recorded root did not resolve; its identity is not recorded yet — re-checking on the backoff cadence: %v", p.ID, repoErr)
			}
			continue
		}
		repoID := repo.ID
		if p.RepoID != "" {
			if cancelProbe != nil {
				cancelProbe()
			}
			continue
		}
		// AVAILABILITY IS NOT IDENTITY, and this write is permanent — the
		// one-way writer will never replace it (#3530 review id 3915518804).
		// RepoFromPath succeeding proves a repository is reachable at the
		// recorded path, not that it is the registered checkout: a
		// replacement clone answers, and a vanished nested root resolves
		// UPWARD into whatever encloses it. Either would bind this project to
		// a stranger forever, and every later missing-path delete and
		// personal-policy decision would target that stranger.
		//
		// ResolveRegisteredProjectRepo is the proof that exists for this:
		// exact-workspace match plus the record's own checkout marker.
		// Unproven simply means not yet — the entry is latched and the retry
		// tries again.
		provenRepo, ok := config.ResolveRegisteredProjectRepo(probeCtx, p)
		if cancelProbe != nil {
			cancelProbe()
		}
		switch {
		case ok && provenRepo.ID == repoID:
			if _, err := config.ReconcileProjectRepoID(p.ID, repoID, identityWriteWanted(fence, repoID)); err != nil {
				// The proof is established — the retry only re-does the write.
				owed[p.ID] = projectIdentityOwedEntry{repoID: repoID, proven: true}
				warn.Printf("project identity: project %s resolves to repo %s but its identity could not be recorded; retrying on the backoff cadence — until it succeeds, a path that goes away falls back to a provisional identity: %v", p.ID, repoID, err)
			}
		case ok:
			// The proof named a DIFFERENT identity than the resolution a
			// moment earlier did — the same marked checkout, its repository's
			// identity root moved in between (#3530 review id 3919604357). The
			// proof wins, because it is the evidence about which checkout
			// this is.
			repoID = provenRepo.ID
			if _, err := config.ReconcileProjectRepoID(p.ID, repoID, identityWriteWanted(fence, repoID)); err != nil {
				owed[p.ID] = projectIdentityOwedEntry{repoID: repoID, proven: true}
				warn.Printf("project identity: project %s's checkout is verified under %s rather than the identity its path resolved to, but that could not be recorded; retrying on the backoff cadence: %v", p.ID, repoID, err)
			}
		default:
			// The PROOF is what failed — a marker read that timed out or
			// could not be read — and that is just as unfinished as a failed
			// write (#3530 review id 3918535472). Latched UNPROVEN, so the
			// retry re-establishes it rather than inheriting a claim about a
			// checkout it never verified.
			owed[p.ID] = projectIdentityOwedEntry{repoID: repoID}
			warn.Printf("project identity: project %s resolves to repo %s but its checkout could not be verified as that project's own, so its identity is not recorded yet; re-checking on the backoff cadence", p.ID, repoID)
		}
	}
	return owed
}

// healProjectIdentities is the retry half: on the shared backoff clock it
// re-attempts whatever reconcileProjectIdentities owed — a write that failed,
// a proof that could not be taken, or a registry that could not be listed at
// all. Runs on the poll goroutine, every tick, and touches no filesystem
// unless something is owed and the backoff says so.
func (m *Manager) healProjectIdentities() {
	m.mu.Lock()
	empty := len(m.projectIdentityOwed) == 0
	due := !nowFunc().Before(m.projectIdentityNextAttempt)
	m.mu.Unlock()
	if empty || !due {
		return
	}
	changed := m.retryOwedProjectIdentities()
	m.mu.Lock()
	if changed {
		m.projectIdentityFailures = 0
		m.projectIdentityNextAttempt = nowFunc()
	} else {
		m.projectIdentityFailures++
		m.projectIdentityNextAttempt = nowFunc().Add(projectIdentityBackoffFor(m.projectIdentityFailures))
	}
	m.mu.Unlock()
}

// retryOwedProjectIdentities re-attempts the durable identity writes the boot
// pass proved but could not persist (#3530 review id 3916912922).
//
// Only the WRITE is retried for a proven entry — the proof was established
// when it latched, so this cannot bind a project to a replacement checkout
// that has taken the path since. An unproven entry re-establishes its proof
// first. An entry is dropped when the write succeeds or when the writer
// reports nothing was owed (an identity is already recorded, or the record is
// gone); anything else keeps it for the next pass.
func (m *Manager) retryOwedProjectIdentities() bool {
	m.mu.Lock()
	owed := m.projectIdentityOwed
	m.mu.Unlock()
	if len(owed) == 0 {
		return false
	}
	// The registry-read sentinel from an enumeration failure re-runs the whole
	// pass rather than one entry's write.
	if _, sentinel := owed[""]; sentinel {
		fresh := reconcileProjectIdentities(m.warn(), m.err(), m.identityTransitionUnfenced)
		m.mu.Lock()
		m.projectIdentityOwed = fresh
		changed := len(fresh) != len(owed)
		for id, e := range fresh {
			if e != owed[id] {
				changed = true
			}
		}
		m.mu.Unlock()
		return changed
	}
	// The registry is read ONCE for the whole pass, and only when an unproven
	// entry needs it: a proven entry's retry is the write alone.
	var projects []config.Project
	projectsRead := true
	for _, entry := range owed {
		if entry.proven {
			continue
		}
		listed, err := config.ListProjects()
		// A failed LIST is not evidence that a project is gone (#3530 review
		// id 3919195000). Dropping unproven entries on it would leave the
		// latch with no work for a path that resolves — so repairing the
		// registry could never complete the proof for the rest of this daemon
		// run, which is the defect the latch exists to prevent.
		projectsRead = err == nil
		projects = listed
		break
	}
	remaining := make(map[string]projectIdentityOwedEntry, len(owed))
	changed := false
	for projectID, entry := range owed {
		if !entry.proven {
			if !projectsRead {
				remaining[projectID] = entry
				continue
			}
			// Re-establish the proof before writing anything. Absence of a
			// record, or a proof that now names a DIFFERENT identity, drops
			// the entry: the first has nothing to write to, and the second
			// means the checkout at that path is not what the pass resolved,
			// which a later pass or a restart re-derives from scratch.
			project, found := projectByID(projects, projectID)
			if !found {
				changed = true
				continue
			}
			provenRepo, ok := config.ResolveRegisteredProjectRepo(context.Background(), project)
			if !ok {
				remaining[projectID] = entry
				continue
			}
			if entry.repoID != "" && provenRepo.ID != entry.repoID {
				// The proof named a different identity than the pass
				// resolved — the checkout is this project's, but its
				// repository's identity root moved. The write goes to the
				// identity just proven. An empty candidate needs no notice —
				// the probe that latched it never named one to contradict.
				m.info().Printf("project identity: project %s's checkout is verified under %s rather than the %s it resolved to; recording the identity it actually has", projectID, provenRepo.ID, entry.repoID)
			}
			entry.repoID = provenRepo.ID
			entry.proven = true
			changed = true
		}
		wrote, err := config.ReconcileProjectRepoID(projectID, entry.repoID, m.identityTransitionUnfenced(entry.repoID, entry.repoID))
		switch {
		case errors.Is(err, config.ErrIdentityWriteDeclined):
			// CONSUMED rather than retried (#3530 review id 3920441888): a
			// delete holds this identity, and keeping the entry would write
			// it the moment that fence cleared — on a proof taken before the
			// delete ran. A later pass re-derives one if the project is still
			// there to prove it.
			changed = true
			m.info().Printf("project identity: project %s's identity %s is held by a delete; abandoning the pending write rather than retrying it after the delete finishes", projectID, entry.repoID)
			continue
		case err != nil:
			remaining[projectID] = entry
			continue
		}
		changed = true
		if wrote {
			m.info().Printf("project identity: project %s's identity %s is recorded after all; an absent path now addresses this project as itself", projectID, entry.repoID)
		}
	}
	if changed {
		m.mu.Lock()
		m.projectIdentityOwed = remaining
		m.mu.Unlock()
	}
	return changed
}

func projectByID(projects []config.Project, id string) (config.Project, bool) {
	for _, project := range projects {
		if project.ID == id {
			return project, true
		}
	}
	return config.Project{}, false
}

// identityTransitionUnfenced is identityTransitionFenced as a predicate to be
// re-asked later — by config, under the registry lock, immediately before a
// durable identity write (#3530 review id 3920131413). A fence read before the
// lock only orders the two calls; this makes the decision itself ordered
// against the write.
func (m *Manager) identityTransitionUnfenced(from, to string) func() bool {
	return func() bool { return !m.identityTransitionFenced(from, to) }
}

// identityTransitionFenced reports that a delete holds either end of an
// identity transition (#3530 review ids 3915518792, 3919604386, 3919824579).
//
// Both ends matter. A delete on the SOURCE owns the identity the record is
// filed under right now. A delete on the DESTINATION resolved no registry row
// — the row still answers to the source — so it cannot deregister a project
// that acquires that identity mid-delete: the project would be archived under
// it and come back on the next start. Neither fence is ever COPIED across the
// transition, because a copy at an identity its delete does not own would
// never be cleared; they are only read.
func (m *Manager) identityTransitionFenced(from, to string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, fenced := m.projectDeletes[from]; fenced {
		return true
	}
	_, fenced := m.projectDeletes[to]
	return fenced
}

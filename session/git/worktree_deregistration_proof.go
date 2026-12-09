package git

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// This file owns the deregistration PROOF behind distinguishListingMiss: the
// evidence a `git worktree list` miss must carry before it may authorize the
// os.RemoveAll fallback (#8003, the round-2 review of #7992).
//
// A miss proves deregistration only when every one of these holds:
//
//   - POSITIVE IDENTIFICATION. The origin's metadata root is positively
//     identified — a present .git directory or gitdir redirect, or a bare
//     layout every one of whose structural observations answered. A failure
//     to locate or inspect the root is UNKNOWN whatever error it wraps: only
//     a positively identified root can yield absence, so resolveRepoMetadataRoot
//     now reports its failures as errMetadataRootUnidentified instead of the
//     raw ENOENT distinguishListingMiss used to read as a proven miss.
//   - COMPLETE LISTING. Every admin leaf under the identified root's
//     worktrees/ is accounted for in the listing. `git worktree list` silently
//     omits a registration whose admin gitdir it cannot read (measured, git
//     2.43), so a leaf whose gitdir cannot be read, or whose gitdir names a
//     path the listing omits, makes the listing incomplete and the miss
//     unprovable. A leaf still naming this worktree while the listing misses
//     it is likewise disqualifying.
//   - OCCUPANT ARBITRATION. The occupant at the recorded path arbitrates what
//     the listing cannot: its own .git pointer names the admin leaf it was
//     registered under, and a leaf that is GONE under the positively
//     identified root is a deregistration CANDIDATE. On a probe that can
//     authorize a delete, a listed same-basename entry still disqualifies it —
//     a gone leaf cannot distinguish this worktree's deregistration from a
//     same-repository orphan's stale pointer (N1) — so only the reset's
//     post-remove verification, which authorizes no delete, may drop the
//     same-basename rule on this arm (#8003 item 4, option (a)).
//
// The fail-closed sentinels below let distinguishListingMiss classify the
// occupant probe's answer without mistaking a wrapped error for absence.

// errMetadataRootUnidentified marks a failure to positively identify the
// origin's metadata root: <repo>/.git absent without the bare layout proving
// itself, a stat that could not answer, or an unreadable gitdir redirect.
// Whatever error it wraps, the classification is UNKNOWN — absence can only
// come out of a positively identified root.
var errMetadataRootUnidentified = errors.New(
	"the origin's metadata root could not be positively identified")

func metadataRootUnidentified(what string, inner error) error {
	return fmt.Errorf("%w: %s: %w", errMetadataRootUnidentified, what, inner)
}

// errOccupantPointerGone marks the occupant carrying no .git pointer at all —
// ambiguous evidence: a genuine deregistration orphan (the #802 partial-remove
// state) or an unrelated directory the recorded path was retargeted onto.
var errOccupantPointerGone = errors.New(
	"the occupant at the recorded path carries no .git pointer")

// errRegistrationLeafGone marks a deregistration CANDIDATE: the occupant's own
// .git names an admin leaf under a positively identified metadata root, and
// that leaf is gone. The candidate still needs the listing proven complete —
// and, on a delete-authorizing probe, no listed same-basename entry (N1: a
// same-repository orphan's stale .git produces identical evidence).
var errRegistrationLeafGone = errors.New(
	"the registration leaf the occupant's .git names is gone")

// probeMissedOccupantRegistration runs the occupant side of the miss
// arbitration under the shared pointer-check deadline: the occupant's .git
// pointer, the positively identified metadata root it must resolve into, and
// the admin leaf it names. It returns the resolved leaf and:
//
//   - nil — the occupant is bound bidirectionally to its live registration:
//     still git-owned; the miss was a comparison artifact (retarget).
//   - errRegistrationLeafGone — the occupant's .git names a leaf under the
//     identified root, and that leaf is gone: a deregistration candidate the
//     caller must still clear against the listing.
//   - errOccupantPointerGone — no .git pointer at the occupant: ambiguous, the
//     caller must finish the proof from the listing's completeness.
//   - errMetadataRootUnidentified — the root could not be positively
//     identified: unknown.
//   - errWorktreeIdentityMismatch — the occupant vouches for the worktree but
//     its registration describes a different path or a different origin:
//     still git-owned; unknown.
//   - any other error — the occupant's linkage could not be examined: unknown.
//
// This is VerifyRegisteredWorktreeOccupant's logic plus the one extra
// arbitration the deletion path needs: the leaf-gone proof the archive-path
// twin never needed (a genuine archive is always registered). The check runs
// under one boundedPointerCheckValue flight keyed apart from the archive
// path's "occupant" kind so the two never share an in-flight answer.
func probeMissedOccupantRegistration(worktreePath, repoPath string) (string, error) {
	return boundedPointerCheckValue("miss\x00"+repoPath, worktreePath, func(path string) (string, error) {
		leaf, err := verifyWorktreePointerShape(path)
		if err != nil {
			if pathutil.IsAbsent(err) {
				return "", fmt.Errorf("%w: %v", errOccupantPointerGone, err)
			}
			return "", err
		}
		// The origin's REAL metadata directory, positively identified: a
		// failure to locate or inspect it is errMetadataRootUnidentified —
		// unknown — never a root the listing's absence could be read from.
		metadataRoot, err := resolveRepoMetadataRoot(repoPath)
		if err != nil {
			return "", err
		}
		targetRoot := filepath.Dir(filepath.Dir(leaf))
		if pathutil.ResolveForCompare(targetRoot) != pathutil.ResolveForCompare(metadataRoot) {
			return "", worktreeIdentityMismatchf(
				"worktree pointer under %s resolves into %s, not this origin's metadata %s — the occupant belongs to a different repository",
				path, targetRoot, metadataRoot,
			)
		}
		// A leaf the occupant's .git names but that no longer exists is the
		// deregistration proof this arbitration exists for — IF the absence is
		// real. The leaf's own ENOENT also reports a dangling or unreadable
		// ancestor, so the admin directory that must hold it has to answer.
		if _, err := os.Lstat(leaf); err != nil {
			if !pathutil.IsAbsent(err) {
				return "", fmt.Errorf("registration leaf %s could not be inspected: %w", leaf, err)
			}
			if err := proveAdminLeafGone(leaf); err != nil {
				return "", err
			}
			return leaf, fmt.Errorf("%w: %s", errRegistrationLeafGone, leaf)
		}
		// The leaf is present: the bidirectional binding decides. Its gitdir
		// backpointer must name the occupant back — a registration describing a
		// different path (the retarget case) is still git-owned.
		backpointer, err := readWorktreeBackpointer(leaf)
		if err != nil {
			return "", err
		}
		occupantPointer := filepath.Join(path, ".git")
		if pathutil.ResolveForCompare(backpointer) != pathutil.ResolveForCompare(occupantPointer) {
			return "", worktreeIdentityMismatchf(
				"worktree registration %s points back at %s, not this occupant's %s — the occupant is not the worktree its registration describes",
				leaf, backpointer, occupantPointer,
			)
		}
		return leaf, nil
	})
}

// proveAdminLeafGone verifies an ENOENT answer on the leaf itself really means
// "the leaf is gone": the same ENOENT reports a dangling or unreadable
// ancestor, so the directory that must hold the leaf has to answer — either by
// listing (the leaf is absent inside a readable admin directory) or by being
// absent itself (no admin directory exists at all, so no registration can).
//
// "Has to answer" is Lstat-first, not a bare ReadDir (#8003, the completeness
// twin of item 5 in noRegistrationMetadataRemains): ReadDir follows the final
// symlink, so a `worktrees` that is itself a dangling link — or a
// non-directory — reads ENOENT/ENOTDIR and pathutil.IsAbsent folds both into
// "absent itself", vacuously proving the leaf gone while the registry a
// dangling link names may hold live leaves on a volume the stat could not see.
// Lstat does not follow links, so a non-directory at the admin path (a link,
// resolvable or not, or a plain file) is a FAILED proof, never absence — only
// a genuine directory, readable, or a name proven genuinely absent (its name
// unoccupied, reached through a resolvable component) may answer.
func proveAdminLeafGone(leaf string) error {
	adminDir := filepath.Dir(leaf)
	lst, lerr := os.Lstat(adminDir)
	switch {
	case lerr == nil && !lst.IsDir():
		return fmt.Errorf("cannot prove registration leaf %s is gone: its admin directory %s is not a directory (a symlink or file)", leaf, adminDir)
	case lerr == nil:
		if _, err := os.ReadDir(adminDir); err != nil {
			return fmt.Errorf("cannot prove registration leaf %s is gone: its admin directory %s could not be read: %w", leaf, adminDir, err)
		}
		return nil
	case pathutil.IsAbsent(lerr):
		// "No admin directory" counts only when every path component above it
		// resolved (#8003 M2): the same ENOENT reports a dangling ancestor —
		// an origin.git symlink to an unmounted volume reads absent through
		// the dead link while the registry it names may hold live leaves on
		// the volume the stat could not see. ResolveForCompareWith reports
		// exactly that component as ErrUnresolvedComponent; a component it
		// could not inspect is likewise not proven absent.
		if _, rerr := pathutil.ResolveForCompareWith(adminDir, filepath.EvalSymlinks, os.Lstat); rerr != nil {
			return fmt.Errorf("cannot prove registration leaf %s is gone: its admin directory %s reads absent through a component that could not be resolved: %w", leaf, adminDir, rerr)
		}
		return nil // no admin directory exists at all — no registration can
	default:
		return fmt.Errorf("cannot prove registration leaf %s is gone: its admin directory %s could not be inspected: %w", leaf, adminDir, lerr)
	}
}

// resolveRepoMetadataRoot returns the origin's actual git metadata directory:
// `<repoPath>/.git` when that is a directory, or the target of its gitdir
// redirect for a `git init --separate-git-dir` layout (#3278 review) — the
// repo is present in the callers' mode, so the redirect is readable — or
// repoPath itself when the bare layout proves itself. Either resolved dir is
// then followed through commondir: a LINKED worktree's .git names its
// per-worktree admin dir, which is never the root — the root is the common
// dir that owns the shared registry (N2).
//
// Only a POSITIVELY identified root is returned (#8003): every failure to
// locate or inspect the metadata — an absent `.git` with a bare layout that
// cannot verify, a stat that could not answer, an unreadable redirect — is
// errMetadataRootUnidentified, whatever error it wraps. The listing-miss
// arbitration used to read the raw ENOENT of a bare root whose metadata could
// not be inspected as a proven deregistration; a failure here is unknown, and
// only a positively identified root can yield absence.
func resolveRepoMetadataRoot(repoPath string) (string, error) {
	dotGit := filepath.Join(repoPath, ".git")
	// A `.git` symlink — to the metadata directory OR to a gitdir redirect
	// file — is a layout git accepts (#3278 review). Resolve it first: the
	// bounded redirect reader deliberately refuses to follow links, so
	// handing it the unresolved symlink would always fail with ELOOP and
	// refuse every ordinary kill of such an origin's archives.
	resolved := dotGit
	if lst, err := os.Lstat(dotGit); err == nil && lst.Mode()&os.ModeSymlink != 0 {
		if r, evalErr := filepath.EvalSymlinks(dotGit); evalErr == nil {
			resolved = r
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// No `.git` child: the only layout that can still identify a
			// metadata root at repoPath is the bare one — and it must prove
			// itself. bareMetadataLayout's determinate answers both fail the
			// identification (not bare is not "no root": it is "the root could
			// not be found"), and its failed observations cannot answer at all.
			bare, bareErr := bareMetadataLayout(repoPath, os.Stat)
			switch {
			case bareErr != nil:
				return "", metadataRootUnidentified(
					fmt.Sprintf("the origin has no .git at %s and its bare layout could not be inspected", repoPath),
					bareErr)
			case bare:
				return repoPath, nil
			}
		}
		return "", metadataRootUnidentified(
			fmt.Sprintf("origin metadata %s could not be inspected", resolved), err)
	}
	if info.IsDir() {
		return followRepoCommonDir(resolved)
	}
	target, err := readGitdirPointerFile("origin metadata redirect", resolved, repoPath)
	if err != nil {
		return "", metadataRootUnidentified(
			fmt.Sprintf("origin metadata redirect %s could not be read", resolved), err)
	}
	// Positively verify the redirect target before handing it to
	// followRepoCommonDir, the way the directory arm does (os.Stat(resolved)
	// above already answered and IsDir held). The target was previously passed
	// uninspected: a target that vanished between the listing and this
	// arbitration — an unmounted separate-git-dir volume, a metadata
	// relocation in flight — makes followRepoCommonDir read <target>/commondir
	// as ENOENT (the parent is gone) and answer "a main gitdir carries no
	// commondir", returning the nonexistent target as a positively identified
	// root. Only a positively identified root can yield absence, so a target
	// that cannot be inspected, or is not a directory, is unknown (#8003).
	targetInfo, statErr := os.Stat(target)
	if statErr != nil {
		return "", metadataRootUnidentified(
			fmt.Sprintf("origin metadata redirect target %s could not be inspected", target), statErr)
	}
	if !targetInfo.IsDir() {
		return "", metadataRootUnidentified(
			fmt.Sprintf("origin metadata redirect target %s is not a directory", target),
			errors.New("redirect target is not a directory"))
	}
	return followRepoCommonDir(target)
}

// followRepoCommonDir returns the repository's COMMON dir for a resolved
// .git/gitdir: the directory itself, or the target of its commondir redirect
// when it is a LINKED worktree's per-worktree admin dir. git writes commondir
// only inside a linked worktree's gitdir (<common>/worktrees/<name>),
// pointing back at the real common dir — the directory that owns worktrees/,
// HEAD, objects and refs.
//
// A per-worktree admin dir is never a positively identified metadata root
// (#8003's carried N2): config's repo discovery can record a bare
// repository's linked worktree as the session root (config/repo.go), and its
// .git resolves to <bare>/worktrees/<name> — which has no worktrees/ of its
// own, so the completeness check enumerated nothing and read the listing as
// trivially complete while the shared registry silently dropped an
// unreadable leaf. Only the common dir can answer for the registry.
func followRepoCommonDir(gitdir string) (string, error) {
	commondirPath := filepath.Join(gitdir, "commondir")
	// The bounded pointer reader — O_NOFOLLOW, regular-file check, size cap —
	// not os.ReadFile: an oversized or special commondir (a link to
	// /dev/zero) must fail the identification, not exhaust the heap.
	target, err := readBoundedPointerLine("commondir redirect", commondirPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return gitdir, nil // a main gitdir carries no commondir
		}
		return "", metadataRootUnidentified(
			fmt.Sprintf("commondir %s could not be read", commondirPath), err)
	}
	if target == "" {
		return "", metadataRootUnidentified(
			fmt.Sprintf("commondir %s is empty", commondirPath),
			errors.New("empty commondir redirect"))
	}
	// A relative commondir resolves the way git resolves it on access — against
	// the kernel's spelling of the directory holding it, never lexically
	// (#8003 F2). A gitdir whose ancestors the kernel cannot spell is
	// uninspectable, not a join. The arm is verdict-neutral today — both
	// spellings canonicalize through ResolveForCompare before the ownership
	// check — and correct everywhere the spelling itself could outlive it.
	if !filepath.IsAbs(target) {
		resolved, rerr := pathutil.ResolveRelativeTarget(gitdir, target, filepath.EvalSymlinks)
		if rerr != nil {
			return "", metadataRootUnidentified(
				fmt.Sprintf("commondir target %q is uninspectable", target), rerr)
		}
		target = resolved
	}
	target = filepath.Clean(target)
	info, err := os.Stat(target)
	if err != nil {
		return "", metadataRootUnidentified(
			fmt.Sprintf("commondir target %s could not be inspected", target), err)
	}
	if !info.IsDir() {
		return "", metadataRootUnidentified(
			fmt.Sprintf("commondir target %s is not a directory", target),
			errors.New("commondir target is not a directory"))
	}
	// A commondir identifies the root only when it is one git actually writes:
	// inside <common>/worktrees/<name>, pointing back at <common>. Both halves
	// are required — anything that can rewrite git's admin files can plant a
	// redirect at ANOTHER repository's common dir, whose absent worktrees/
	// then reads vacuously complete while the real registry's leaves are still
	// live (#8003's post-#8015 item 1), or chain it through a target that is
	// itself an admin dir.
	resolvedGitdir := pathutil.ResolveForCompare(gitdir)
	resolvedTarget := pathutil.ResolveForCompare(target)
	if filepath.Dir(resolvedGitdir) != filepath.Join(resolvedTarget, "worktrees") {
		return "", metadataRootUnidentified(
			fmt.Sprintf("commondir %s names %s, which does not own the redirecting gitdir %s under its worktrees/", commondirPath, target, gitdir),
			errors.New("commondir target does not own the redirecting gitdir"))
	}
	if _, err := os.Lstat(filepath.Join(resolvedTarget, "commondir")); err == nil {
		return "", metadataRootUnidentified(
			fmt.Sprintf("commondir target %s carries a commondir of its own — a chained redirect, not a common dir", target),
			errors.New("chained commondir redirect"))
	} else if !os.IsNotExist(err) {
		return "", metadataRootUnidentified(
			fmt.Sprintf("commondir target %s could not be checked for a redirect of its own", target), err)
	}
	return resolvedTarget, nil
}

// requireCompleteAbsenceProof finishes the miss arbitration for an occupant
// with no .git pointer: the ONLY evidence left is the listing itself, and a
// listing proves absence only when every admin leaf under a positively
// identified metadata root is accounted for in it. It runs under one bounded
// op so a stalled metadata filesystem surfaces as a deadline (unknown), not an
// unbounded syscall.
func requireCompleteAbsenceProof(porcelain, repoPath, worktreePath string) error {
	_, err := BoundedFSOp("proving every admin leaf under "+repoPath+" is accounted for in the listing",
		func() (struct{}, error) {
			metadataRoot, err := resolveRepoMetadataRoot(repoPath)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, requireAdminLeavesAccounted(porcelain, metadataRoot, worktreePath)
		})
	return err
}

// requireListingCompleteBeforePrune re-proves that `git worktree list --porcelain
// -z` is a COMPLETE set of the repo's registrations before the repo-wide `git
// worktree prune` in pruneWorktreeRegistrations runs. It is the pre-prune twin
// of requireCompleteAbsenceProof, applied to the guard whose job (#8142 C1) is to
// skip the prune while ANY registration in the repo — including ones no session
// record names — is in an unknown state.
//
// The prune guard otherwise authorizes the prune using only the entries git
// PRINTED: it stats each listed entry's worktree-side <path>/.git and prunes when
// every one answered. But `git worktree list` silently omits any registration
// whose admin leaf's `gitdir` file it cannot read (measured, git 2.43: chmod 000,
// empty and missing gitdir all drop the entry while the leaf stays behind), AND
// `git worktree prune` deletes that omitted registration all the same. The
// omitted-but-live registration is therefore invisible to the per-entry stat
// loop, which would authorize the prune over it and the prune would destroy it.
//
// This resolves the repo's positively identified metadata root (resolveRepoMetadataRoot)
// and enumerates <root>/worktrees/, requiring each leaf's gitdir backpointer to be
// readable and to name a worktree the listing carries — requireAdminLeavesAccounted
// with an empty target, since the repo-wide prune has no single worktree being
// arbitrated. Any unreadable or unaccountable leaf makes the listing incomplete
// and the prune must skip the whole pass ("could not prove the listing
// complete"), exactly the way the miss arbitration fails closed on the
// listing-miss path. It runs under one bounded op so a stalled metadata
// filesystem surfaces as a deadline (unknown, fail closed), not an unbounded
// syscall hanging the reset.
func requireListingCompleteBeforePrune(porcelain, repoRoot string) error {
	_, err := BoundedFSOp("proving every admin leaf under "+repoRoot+" is accounted for in the listing before pruning",
		func() (struct{}, error) {
			metadataRoot, err := resolveRepoMetadataRoot(repoRoot)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, requireAdminLeavesAccounted(porcelain, metadataRoot, "")
		})
	return err
}

// requireAdminLeavesAccounted fails the absence proof unless every admin leaf
// under the identified root is accounted for in the listing: each leaf's
// gitdir must be readable and must name a worktree the listing carries. git
// silently omits a registration whose gitdir it cannot read (measured, git
// 2.43: chmod 000, empty and missing gitdir all drop the entry while the leaf
// stays behind), so an unaccountable leaf makes the listing incomplete and a
// miss under it proves nothing. A leaf still naming THIS worktree while the
// listing missed it disqualifies the proof the same way — the registration
// survived under a spelling the listing did not match. Non-directory entries
// git ignores are skipped; symlinked leaves are accounted like real ones
// because git's scan follows them.
//
// An empty worktreePath disables the "still names this worktree" arm: the
// repo-wide prune guard (pruneWorktreeRegistrations) authorizes a single
// `git worktree prune` for EVERY registration in the repo — including ones no
// session record names — so it has no single worktree whose survival under a
// misspelled listing would be disqualifying on its own. It asks only whether
// the listing is COMPLETE, and a leaf whose gitdir is unreadable, or whose
// named path the listing omits, fails that proof closed exactly the same way
// — the omitted-but-live registration is the case the prune guard exists to
// protect (#8142 C1).
func requireAdminLeavesAccounted(porcelain, metadataRoot, worktreePath string) error {
	worktreesDir := filepath.Join(metadataRoot, "worktrees")
	// Lstat before ReadDir (#8003, the completeness twin of item 5 in
	// noRegistrationMetadataRemains): ReadDir follows the final symlink, so a
	// `worktrees` that is itself a dangling link — or a non-directory — reads
	// ENOENT/ENOTDIR and pathutil.IsAbsent folds both into "absent", which read
	// the registry as empty and the listing as trivially complete while the
	// registry a dangling link names may hold live leaves on a volume the stat
	// could not see — exactly the fabricated negative the completeness arm of
	// this proof exists to refuse. Lstat does not follow links: a non-directory
	// at the registry path (a link, resolvable or not, or a plain file) makes the
	// listing's completeness UNKNOWN; only a genuine directory, readable and
	// enumerated, or a name proven genuinely absent, may answer.
	lst, lerr := os.Lstat(worktreesDir)
	switch {
	case lerr == nil && !lst.IsDir():
		return fmt.Errorf("the admin worktree registry %s is not a directory (a symlink or file), so the listing cannot be proven complete", worktreesDir)
	case lerr == nil:
		// A genuine directory — read and enumerate it below.
	case pathutil.IsAbsent(lerr):
		return nil // no admin leaves exist — the listing is trivially complete
	default:
		return fmt.Errorf("the admin worktree directory %s could not be inspected: %w", worktreesDir, lerr)
	}
	entries, err := os.ReadDir(worktreesDir)
	if err != nil {
		return fmt.Errorf("the admin worktree directory %s could not be read: %w", worktreesDir, err)
	}
	// The prune guard passes an empty target (no single worktree being
	// arbitrated), so the "still names this worktree" arm below is dormant —
	// only the per-leaf completeness proof (gitdir readable + listing carries
	// the named path) runs. resolvedTarget is left empty in that mode so the
	// arm's guard cannot fire, and the unbounded resolve never runs for a
	// caller that has no target to resolve.
	noTarget := worktreePath == ""
	resolvedTarget := ""
	if !noTarget {
		resolvedTarget = pathutil.ResolveForCompare(worktreePath)
	}
	for _, entry := range entries {
		leaf := filepath.Join(worktreesDir, entry.Name())
		t := entry.Type()
		// os.ReadDir surfaces the directory entry's d_type, which is
		// DT_UNKNOWN (Type()==0) on some NFS and FUSE mounts even for real
		// directories — and 0 is also what a regular file reports, so the
		// two cannot be told apart from Type() alone. A DT_UNKNOWN
		// registration leaf would otherwise be skipped here as a stray
		// file, the proof could return complete, and the prune could
		// destroy the live registration git omitted. Resolve the real type
		// with Lstat — the same call this proof already trusts for the
		// registry path — before allowing the skip to stand.
		if t == 0 {
			info, ierr := os.Lstat(leaf)
			if ierr != nil {
				return fmt.Errorf("admin leaf %s could not be inspected: %w", leaf, ierr)
			}
			t = info.Mode()
		}
		if !t.IsDir() && t&os.ModeSymlink == 0 {
			continue // a stray non-directory entry is invisible to git's scan too
		}
		backpointer, err := readWorktreeBackpointer(leaf)
		if err != nil {
			return fmt.Errorf("admin leaf %s could not be accounted for in the listing: %w", leaf, err)
		}
		registered := filepath.Dir(backpointer)
		if !noTarget && pathutil.ResolveForCompare(registered) == resolvedTarget {
			return fmt.Errorf("admin leaf %s still names this worktree at %s although the listing missed it — "+
				"the registration survived under a spelling the listing could not match", leaf, registered)
		}
		if !listingNamesPath(porcelain, registered) {
			return fmt.Errorf("admin leaf %s names worktree %s, which the listing omits — "+
				"the listing is not complete", leaf, registered)
		}
	}
	return nil
}

// listingNamesPath reports whether the porcelain listing carries an entry for
// path — the same frozen-spelling comparison worktreeListed performs, applied
// to the admin leaf's gitdir target (git prints that path verbatim).
func listingNamesPath(porcelain, path string) bool {
	resolved := pathutil.ResolveForCompare(path)
	for _, field := range strings.Split(strings.TrimSuffix(porcelain, "\x00"), "\x00") {
		if !strings.HasPrefix(field, "worktree ") {
			continue
		}
		entry := strings.TrimPrefix(field, "worktree ")
		if entry == path || pathutil.ResolveForCompare(entry) == resolved {
			return true
		}
	}
	return false
}

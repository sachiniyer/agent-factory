package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// The registry PROBE layer (#1145 split): turning a caller's path into a
// projectBinding — git probes, symlink normalization, the identity re-check —
// plus the checkout-marker reads and mints that binding identity rides on.
// The mutations that consume these (RegisterProject, RebindProjectIfRoot)
// stay in project_registry.go, as do the record writes and path predicates
// the family shares.

// resolveProjectBinding resolves a path to its project binding with no deadline
// of its own — the shape the admission paths (register, rebind, selector
// resolution) want, exactly as RepoFromPath is for repository identity.
func resolveProjectBinding(path string) (projectBinding, error) {
	return resolveProjectBindingContext(context.Background(), path)
}

// resolveProjectBindingContext is resolveProjectBinding for callers that
// promised a budget (#3599). Resolving a binding forks git several times — two
// probes of its own, plus every probe the identity-root resolution runs — and
// the daemon's re-attribution probe runs it against a path that may be wedged
// on a stale mount while a repository it has already gated waits on the answer.
// Those callers need the probes to end when their deadline does.
//
// Each probe's drain allowance comes from that same deadline (#3594) rather
// than from a second constant here: a caller that promised 400ms may be late by
// another 400ms, never dragged toward the 2s default.
func resolveProjectBindingContext(ctx context.Context, path string) (projectBinding, error) {
	abs, err := ResolveUserPath(path)
	if err != nil {
		return projectBinding{}, fmt.Errorf("resolve project path %q: %w", path, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return projectBinding{}, fmt.Errorf("resolve project path %q: %w", abs, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return projectBinding{}, fmt.Errorf("inspect project path %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return projectBinding{}, fmt.Errorf("project path %q is not a directory", resolved)
	}

	commonCmd := exec.CommandContext(ctx, "git", "-C", resolved, "rev-parse", "--show-toplevel", "--git-common-dir")
	commonCmd.WaitDelay = repoProbeWaitDelay(ctx)
	commonOut, err := commonCmd.Output()
	if err != nil {
		// Classified where the child ran (#3504): this resolver runs its own
		// probes, so without this the sentinel never reaches
		// ResolveProjectSelector and a killed git is still reported to the user
		// as "not inside a git repository". The caller's ctx, not a fresh
		// Background: a probe its deadline killed says so in the chain instead
		// of surfacing as an opaque "signal: killed" (#3517, #3599).
		return projectBinding{}, fmt.Errorf("resolve git common directory: %w", markUnansweredProbe(ctx, err))
	}
	commonParts := strings.SplitN(trimGitOutputLine(commonOut), "\n", 2)
	if len(commonParts) != 2 {
		return projectBinding{}, fmt.Errorf("resolve git common directory: unexpected git output %q", strings.TrimSpace(string(commonOut)))
	}
	worktreeRoot, err := filepath.EvalSymlinks(commonParts[0])
	if err != nil {
		return projectBinding{}, fmt.Errorf("resolve git worktree root: %w", err)
	}
	commonDir := commonParts[1]
	if !filepath.IsAbs(commonDir) {
		// git reports --git-common-dir relative to the -C working directory,
		// not relative to --show-toplevel (from a nested path it may be
		// "../../.git").
		commonDir = filepath.Join(resolved, commonDir)
	}
	commonDir, err = filepath.EvalSymlinks(commonDir)
	if err != nil {
		return projectBinding{}, fmt.Errorf("resolve git common directory: %w", err)
	}
	bareCmd := exec.CommandContext(ctx, "git", "--git-dir", commonDir, "rev-parse", "--is-bare-repository")
	bareCmd.WaitDelay = repoProbeWaitDelay(ctx)
	bareOut, err := bareCmd.Output()
	if err != nil {
		return projectBinding{}, fmt.Errorf("inspect git common directory: %w", markUnansweredProbe(ctx, err))
	}
	bare := strings.TrimSpace(string(bareOut))
	if bare != "true" && bare != "false" {
		return projectBinding{}, fmt.Errorf("inspect git common directory: unexpected git output %q", bare)
	}
	markerName, err := checkoutMarkerName()
	if err != nil {
		return projectBinding{}, err
	}
	checkoutRoot := worktreeRoot
	// The identity root the probes above have ESTABLISHED, which is a
	// different question from the workspace root next to it: a bare
	// repository's identity is the bare common directory shared by all of its
	// worktrees, while the checkout being registered is the linked worktree.
	// repoContextFromResolution draws the same line; this names it so the
	// resolution below can be checked against it.
	identityRoot := commonDir
	if bare == "false" {
		checkoutRoot, err = resolveMainRepoRootContext(ctx, "-C", resolved)
		if err != nil {
			return projectBinding{}, fmt.Errorf("project path %q is not inside a git checkout: %w", resolved, err)
		}
		checkoutRoot, err = filepath.EvalSymlinks(checkoutRoot)
		if err != nil {
			return projectBinding{}, fmt.Errorf("resolve git checkout root: %w", err)
		}
		identityRoot = checkoutRoot
	}
	if projectBindingIdentityRaceHookForTest != nil {
		projectBindingIdentityRaceHookForTest()
	}
	// A binding that cannot state its identity must not be committed: the
	// record would be written legacy-shaped, and if the path disappeared
	// before anything re-resolved it, the project would be addressed by a
	// provisional id and miss state already stored under the real one (#3530
	// review id 3914971775). Every other probe here has already succeeded, so
	// a failure at this one is transient — surface it and let the caller retry.
	//
	// This re-check is a git probe like the ones above, so it carries the
	// caller's ctx for the same reason they do: a caller that promised a
	// deadline — the daemon's re-attribution probe, reaching here through
	// ProjectCheckoutMatchesContext — must not be held past it by a git wedged
	// on a stale mount. RepoFromPath is RepoFromPathContext(context.Background(),
	// ...), so the unbounded wrapper silently drops that deadline; the bounded
	// form keeps it (#3599, restored after #3530 introduced this re-check
	// without it).
	identityRepo, identityErr := RepoFromPathContext(ctx, resolved)
	if identityErr != nil {
		return projectBinding{}, fmt.Errorf("resolve repository identity for %q: %w", resolved, identityErr)
	}
	// One binding, one repository. The resolution above is a SECOND probe of
	// the same path, and a path that changed repositories in between answers
	// both of them successfully — so registration would record repository A's
	// root, checkout root and marker with repository B's id, permanently, and
	// a later delete or policy lookup would target B's state (#3530 review id
	// 3915722459).
	//
	// The id itself still comes from RepoFromPath rather than from
	// RepoIDFromRoot(identityRoot) on purpose: that is the value every runtime
	// consumer computes for this path, and re-deriving it here from a
	// differently-normalised spelling would write down an identity nothing
	// else agrees with — a silent split, which is worse than the collision.
	// What changes is that it must now AGREE with what the earlier probes
	// established, and a disagreement refuses the binding instead of
	// committing a record that describes two repositories at once. Comparison
	// is by identity of the directory, not by spelling, so the normalisation
	// difference above is not itself a disagreement.
	if !sameProjectPath(identityRepo.IdentityPath(), identityRoot) {
		return projectBinding{}, fmt.Errorf("project path %q changed repositories while af was resolving it: its checkout root and marker describe the repository rooted at %s, but its identity now resolves to %s — nothing was registered; retry once the path is stable", resolved, identityRoot, identityRepo.IdentityPath())
	}
	identity := identityRepo.ID
	return projectBinding{
		repoID:             identity,
		root:               filepath.Clean(checkoutRoot),
		checkoutRoot:       filepath.Clean(checkoutRoot),
		relativeRoot:       ".",
		gitCommonDir:       filepath.Clean(commonDir),
		checkoutMarkerPath: filepath.Join(commonDir, checkoutMarkerDirName, markerName),
	}, nil
}

// checkoutMarkerName scopes a checkout identity to one canonical AF home. The
// marker still moves with the Git common directory, while a factory reset of a
// different home has a different file to remove. Hashing keeps an absolute
// home path out of the repository's machine-local metadata.
func checkoutMarkerName() (string, error) {
	home, err := GetConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve AF home for checkout marker: %w", err)
	}
	absHome, err := filepath.Abs(home)
	if err != nil {
		return "", fmt.Errorf("resolve absolute AF home for checkout marker: %w", err)
	}
	digest := sha256.Sum256([]byte(pathutil.ResolveForCompare(absHome)))
	return checkoutMarkerFilePrefix + hex.EncodeToString(digest[:opaqueIDBytes]), nil
}

func ensureCheckoutID(markerPath string) (string, error) {
	checkoutID := ""
	err := WithFileLock(markerPath, func() error {
		data, err := os.ReadFile(markerPath)
		if err == nil {
			checkoutID = strings.TrimSpace(string(data))
			if !checkoutIDPattern.MatchString(checkoutID) {
				return fmt.Errorf("checkout marker %s contains invalid id %q", markerPath, checkoutID)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read checkout marker %s: %w", markerPath, err)
		}
		checkoutID, err = newOpaqueID(checkoutIDPrefix)
		if err != nil {
			return err
		}
		if !checkoutIDPattern.MatchString(checkoutID) {
			return fmt.Errorf("invalid checkout id %q", checkoutID)
		}
		if err := AtomicWriteFile(markerPath, []byte(checkoutID+"\n"), 0o644); err != nil {
			return fmt.Errorf("write checkout marker %s: %w", markerPath, err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return checkoutID, nil
}

func readCheckoutID(markerPath string) (id string, exists bool, err error) {
	data, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read checkout marker %s: %w", markerPath, err)
	}
	id = strings.TrimSpace(string(data))
	if !checkoutIDPattern.MatchString(id) {
		return "", false, fmt.Errorf("checkout marker %s contains invalid id %q", markerPath, id)
	}
	return id, true, nil
}

func projectRootHasCheckoutID(root, checkoutID string) (bool, error) {
	return projectRootHasCheckoutIDContext(context.Background(), root, checkoutID)
}

func projectRootHasCheckoutIDContext(ctx context.Context, root, checkoutID string) (bool, error) {
	info, statErr := os.Stat(root)
	// Same rule as storedProjectMarkerPath above: a root that resolves to nothing
	// carries no marker, and saying so is what lets a moved checkout re-register
	// against a dead old path (#2949 review). Ambiguous failures still error.
	if determinatelyAbsent(statErr) {
		return false, nil
	}
	if statErr != nil {
		return false, fmt.Errorf("inspect last-known project root %s: %w", root, statErr)
	}
	if !info.IsDir() {
		return false, nil
	}
	binding, err := resolveProjectBindingContext(ctx, root)
	if err != nil {
		// A bare git common directory IS its checkout marker's home: the marker
		// lives at <root>/<checkoutMarkerDirName>/<marker name>, exactly where
		// resolveProjectBindingContext writes it when commonDir IS the bare dir,
		// and a bare dir has no .git entry by construction. resolveProjectBinding
		// refuses a bare repository (its --show-toplevel probe needs a work
		// tree), so a caller that hands this function a bare root — the
		// collapsed picker row for a bare-backed project whose linked worktree
		// no longer resolves — reaches this branch with an intact marker and
		// would otherwise fall through to the .git-Lstat shortcut below and read
		// a healthy marker as "no checkout". Detect the bare shape and read the
		// marker directly rather than treating the absence of a .git entry as
		// the absence of the marker.
		//
		// An UNANSWERED bare classification probe must not fall through to the
		// .git-Lstat shortcut below: a bare dir has no .git entry, so the
		// shortcut would read an UNOBSERVED marker as a definitive "no
		// checkout", fabricating a verdict the API's contract reserves for an
		// answered probe (#3599). Propagate bareErr when the classification
		// went unanswered, and fall through only when the bare probe answered —
		// a real exit that proves root is not a git dir, the genuine non-repo
		// directory the shortcut was written for.
		isBare, bareErr := gitDirIsBareContext(ctx, root)
		if bareErr == nil && isBare {
			markerName, markerErr := checkoutMarkerName()
			if markerErr != nil {
				return false, markerErr
			}
			id, exists, readErr := readCheckoutID(filepath.Join(root, checkoutMarkerDirName, markerName))
			if readErr != nil {
				return false, readErr
			}
			return exists && id == checkoutID, nil
		}
		if bareErr != nil && RepoProbeUnanswered(bareErr) {
			return false, fmt.Errorf("inspect bare repository at last-known project root %s: %w", root, bareErr)
		}
		// A caller-owned directory may legitimately reuse a moved checkout's
		// old path. With no .git entry it cannot carry this checkout marker.
		//
		// This shortcut is reached only after the bare probe above ANSWERED —
		// git ran and reported that root is not a git dir — so root is a genuine
		// non-repo directory rather than a bare one whose unanswered probe the
		// branch above already propagated. The Lstat is independent evidence,
		// and a registered project's root always has a .git entry —
		// resolveProjectBinding refuses a bare repository, whose marker the
		// bare branch above reads — every other repository shape has one. A
		// killed probe can reach this point only when the bare probe answered,
		// so a caller cannot read "we could not ask git" as "the marker is not
		// there" (#3599).
		if _, statErr := os.Lstat(filepath.Join(root, ".git")); errors.Is(statErr, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("inspect existing Git metadata at last-known project root %s: %w", root, err)
	}
	id, exists, err := readCheckoutID(binding.checkoutMarkerPath)
	if err != nil {
		return false, err
	}
	return exists && id == checkoutID, nil
}

// projectRootCompetesByGitCommonDir reports whether root is a live git checkout
// whose git common directory DIFFERS from commonDir — the one shape that
// genuinely hosts a competing copy of a shared checkout marker. It is the
// duplicate-marker verdict the ambiguity guards in ResolveProjectSelector,
// RegisterProject and RebindProjectIfRoot consult, and it distinguishes three
// answers the way the rest of the probe layer does (#3599):
//
//   - (false, nil) for a root that cannot host a competing marker. A moved or
//     deleted checkout leaves a determinately-absent last-known root, and a
//     caller-owned directory may legitimately reuse that path — with no .git
//     entry it cannot carry this checkout's marker. A registered project's
//     root always has a .git entry (resolveProjectBinding refuses a bare
//     repository), so the Lstat is independent evidence; the shortcut runs
//     BEFORE the git probe so a plain directory never forks git at all.
//   - (true, nil) for a root that is a live checkout using a common directory
//     different from commonDir: the marker could live at both, so the guard
//     refuses to choose between them.
//   - (_, err) for a probe that never answered (a transient stat or git
//     failure, an unreadable path): the question stays UNKNOWN and the caller
//     must surface it rather than read "we could not ask git" as "the marker is
//     not there" — the rule projectRootHasCheckoutIDContext states and the old
//     bool form of this function violated by collapsing every failure to
//     "different common directory".
//
// The bool it returns is the verdict the duplicate-marker guards want directly:
// true means "this root competes — refuse", false means "this root does not
// compete — accept". The duplicate-marker guards gate this call on the same
// marker prescreen the registry's own writers perform
// (projectRootHasCheckoutID, the oldRootHasMarker check): a recorded root that
// no longer carries the matching checkout marker cannot host a competing copy,
// so it is accepted without asking git about its common directory — including
// the case where a moved checkout's old path was reused by an unrelated git
// repository (a live checkout with a different common directory but no
// matching marker). This function is reached only for a root the prescreen
// confirmed still carries the marker, so a live different-common directory here
// is a genuine competing copy, not the bogus "appears at both" refusal the old
// Collapse-to-false produced for a moved checkout's dead old root.
func projectRootCompetesByGitCommonDir(root, commonDir string) (bool, error) {
	info, statErr := os.Stat(root)
	// Same rule as storedProjectMarkerPath and projectRootHasCheckoutIDContext:
	// a root that resolves to nothing carries no marker, and saying so is what
	// lets a moved checkout resolve (or re-register) against a dead old path.
	if determinatelyAbsent(statErr) {
		return false, nil
	}
	if statErr != nil {
		return false, fmt.Errorf("inspect last-known project root %s: %w", root, statErr)
	}
	if !info.IsDir() {
		return false, nil
	}
	if _, lstatErr := os.Lstat(filepath.Join(root, ".git")); determinatelyAbsent(lstatErr) {
		// A caller-owned directory may legitimately reuse a moved checkout's
		// old path. With no .git entry it cannot carry this checkout marker,
		// the same shortcut projectRootHasCheckoutIDContext takes — independent
		// filesystem evidence that survives an unanswered probe.
		return false, nil
	} else if lstatErr != nil {
		return false, fmt.Errorf("inspect git metadata at last-known project root %s: %w", root, lstatErr)
	}
	binding, err := resolveProjectBinding(root)
	if err != nil {
		// Every .git-bearing root that reaches here is one git can plausibly
		// answer about, so a binding failure is an unanswered probe — never a
		// verdict about the marker. Propagate it; never collapse it to false.
		return false, fmt.Errorf("inspect git common directory at last-known project root %s: %w", root, err)
	}
	return !sameProjectPath(binding.gitCommonDir, commonDir), nil
}

// CheckoutIDsInCommonDir lists every checkout id a repository's common
// directory durably holds — under ANY home's marker file name. A registry row
// records the marker VALUE, not which home minted it, so the ownership
// question a delete asks is "does any checkout-id-* here carry this id", not
// "is this home's file present" (#7854, #7853's ledger lesson: the read is
// af's own evidence, never git's worktree records).
//
// The return distinguishes three answers the caller must not conflate:
// (ids, true, nil) means the marker directory was listed, empty or not;
// (_, false, nil) means it provably does not exist — registration mints into
// the common directory that owns a checkout, so a clone with no marker
// directory never hosted one; and (_, _, err) means evidence exists or might
// exist but could not be read — a marker directory that cannot be listed, or
// a marker file that cannot be verified — which is never "absent".
//
// The read is synchronous and bounded by the CALLER: the daemon's ownership
// scan runs it inside a parked, time-boxed observation.
func CheckoutIDsInCommonDir(commonDir string) (ids []string, present bool, err error) {
	entries, err := os.ReadDir(filepath.Join(commonDir, checkoutMarkerDirName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("list checkout markers under %s: %w", filepath.Join(commonDir, checkoutMarkerDirName), err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasSuffix(name, ".lock") || strings.Contains(name, ".tmp.") || strings.HasSuffix(name, ".tmp") {
			// Companion files are never evidence: WithFileLock leaves a
			// persistent <marker>.lock beside every marker (#7914 review: a
			// prefix-only match reads the empty lock and the invalid-ID
			// error discards every valid marker beside it), and
			// AtomicWriteFile strands a <marker>.tmp.NNN when a write dies
			// between create and rename.
			continue
		}
		if !checkoutMarkerFileName(name) {
			if strings.HasPrefix(name, checkoutMarkerFilePrefix) {
				// Marker-shaped but not a marker name — an id scheme this
				// build does not know. It could hold the row's id, so it is
				// unverifiable evidence, never "absent" and never silently
				// skipped.
				return nil, false, fmt.Errorf("unverifiable checkout-marker file %s under %s", name, filepath.Join(commonDir, checkoutMarkerDirName))
			}
			continue
		}
		id, exists, err := readCheckoutID(filepath.Join(commonDir, checkoutMarkerDirName, name))
		if err != nil {
			return nil, false, err
		}
		if exists {
			ids = append(ids, id)
		}
	}
	return ids, true, nil
}

// checkoutMarkerFileName reports whether name is a real checkout marker file —
// checkoutMarkerFilePrefix followed by exactly one home digest — and not one
// of its companions: ensureCheckoutID's WithFileLock leaves a persistent
// <marker>.lock beside every marker, and AtomicWriteFile can strand a temp
// name, both of which a prefix-only match would read as markers and fail on
// (#7914 review: the lock is empty, so readCheckoutID's invalid-ID error
// would discard every valid marker alongside it).
func checkoutMarkerFileName(name string) bool {
	rest, ok := strings.CutPrefix(name, checkoutMarkerFilePrefix)
	if !ok || len(rest) != opaqueIDBytes*2 {
		return false
	}
	for _, c := range rest {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// projectBindingIdentityRaceHookForTest, when non-nil, runs between the probes
// that establish a path's checkout root, common directory and marker and the
// resolution that names its repository identity. That window is #3530 review
// id 3915722459's entire subject and nothing else can hold it open: a real
// mount flip or worktree re-point lands inside microseconds, so a test that
// races it pins nothing.
var projectBindingIdentityRaceHookForTest func()

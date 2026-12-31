package session

import (
	"path/filepath"

	"github.com/sachiniyer/agent-factory/config"
)

// repoIDForStorage returns the durable per-repo key for a checkpoint. A loaded
// instance keeps the key of its containing file; a fresh instance captures its
// Git identity or historical raw-path fallback on first save.
func (i *Instance) repoIDForStorage() string {
	return i.repoIDForStorageResolving(nil)
}

// repoIDForStorageResolving is repoIDForStorage for one pass over many rows.
// pathIDs, when set, holds what RepoIDForStoragePath answered earlier in the
// pass for each workspace path, so a worktree-less row whose path an earlier
// row already resolved reuses that answer. Without it, a stop that holds
// thousands of such rows, none of them pinned, runs one git probe per row
// (#8861).
func (i *Instance) repoIDForStorageResolving(pathIDs map[string]string) string {
	i.mu.RLock()
	remembered := i.storageRepoID
	i.mu.RUnlock()
	if remembered != "" {
		return remembered
	}

	root := i.GetRepoPath()
	derived := ""
	if root != "" {
		// GitWorktree.repoPath is already the canonical recorded identity —
		// daemon create stores RepoContext.IdentityPath there — so this hashes
		// a path already KNOWN to be the identity root rather than inventing
		// one for a path that would not resolve. That is the canonical role
		// (#3530), and it must keep producing a real repo id: this value is the
		// durable instances/<repoID> key, so a namespaced one would re-key
		// every session on disk. Bit-identical to what this computed before.
		//
		// Resolving through git again could adopt an enclosing repository if
		// the origin disappears before this fresh row's first checkpoint.
		derived = config.RepoIDFromRoot(filepath.Clean(root))
	} else {
		// Worktree-less remote rows carry only the requested workspace path,
		// which retains the historical direct-resolution behavior.
		if id, ok := pathIDs[i.Path]; ok {
			derived = id
		} else {
			derived = storagePathRepoID(i.Path)
			if pathIDs != nil {
				pathIDs[i.Path] = derived
			}
		}
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.storageRepoID == "" {
		i.storageRepoID = derived
	}
	return i.storageRepoID
}

// PinStorageRepoID records the authoritative key used by an instance's first
// successful durable write. A later checkpoint must not re-resolve a
// worktree-less row's Path after that checkout disappears or is repurposed.
func (i *Instance) PinStorageRepoID(repoID string) {
	if repoID == "" {
		return
	}
	i.mu.Lock()
	if i.storageRepoID == "" {
		i.storageRepoID = repoID
	}
	i.mu.Unlock()
}

// storagePathRepoID is RepoIDForStoragePath, the git probe for an unpinned
// worktree-less row; a seam so a test can count the probes (#8861).
var storagePathRepoID = RepoIDForStoragePath

// RepoIDForStoragePath returns Git identity or the historical raw-path hash for
// an unpinned session, preserving durable keys independently of display aliases.
func RepoIDForStoragePath(path string) string {
	if repo, err := config.RepoFromPath(path); err == nil {
		return repo.ID
	}
	return config.RepoIDFromRoot(path)
}

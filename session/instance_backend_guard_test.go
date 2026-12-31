package session

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// backendReadersUnderLock is the allowlist of functions permitted to touch the
// Instance.backend field directly. Every entry either holds i.mu across the read
// or is documented below as running before the instance is reachable by another
// goroutine.
//
//   - currentBackend / capabilitiesLocked — the synchronized accessors themselves.
//   - SetBackend / bindProvisionResult / retainProvisionResultCleanup — the
//     writers; all take i.mu.Lock.
//   - AgentServer / agentServerLocked / reprovisionRemote / toInstanceDataLocked —
//     read inside an i.mu section they or their callers established.
//   - previewTabSnapshotByID (behind PreviewTabSnapshotByID and
//     PreviewTabRowsSnapshotByID) — snapshots the backend while its stable tab
//     target is selected under i.mu, then performs the potentially blocking
//     capture after releasing the lock.
//   - FromInstanceData — a constructor. It populates a local *Instance that no
//     other goroutine can observe yet, so there is nothing to synchronize with.
//   - resetRemoteRuntime — reads i.backend under i.mu to clear its discharged
//     cleanup identity after a confirmed reap. The whole body runs under the
//     i.mu.Lock it takes at the top, so the read is synchronized.
//   - clearDischargedRuntimeCleanup — reads i.backend under i.mu to clear a
//     confirmed reap's cleanup identity on the ArchiveSandbox known-failure
//     branch, where the in-memory wiring is retained for the abort-to-Lost
//     retry. The whole body runs under the i.mu.Lock it takes at the top, so
//     the read is synchronized.
//   - ReattachSandbox — reads i.backend twice, each time inside an explicit
//     i.mu.Lock section: once to snapshot the backend it will probe, and once
//     to verify the row still holds that backend immediately before binding.
//   - RemoteRuntimeUnbound — reads i.backend under i.mu.RLock to ask whether a
//     remote-workspace row's agent-server transport is currently bound
//     (remoteClient == nil). The daemon's handoff-recovery gate (#5634) calls
//     it to refuse retrying a mission on a client-less row before a readiness
//     wait would burn against the deadRemoteAgentServer sentinel.
//   - PushCredentialPlacement — reads i.backend and its runtime handle under one
//     i.mu.RLock (#5571 W7.8), because a teardown clears that handle under i.mu;
//     reading the backend through currentBackend() and then the handle unlocked
//     is exactly the race the security review of #6433 found.
//   - RuntimeMachine — the same handle, under the same lock, for the same reason:
//     the host-sharing rule reads every live session's machine (#5571 W7.8).
//   - recordReprovisionPlacement — reads the backend kind under one
//     i.mu.RLock, then records the planned placement with no lock held.
//   - DockerStagingDirClaim — reads i.backend under i.mu.RLock so the backend
//     lookup AND runtimeCleanupData's cleanup-pointer copy share the lock the
//     cleanup writers (resetRemoteRuntime, clearDischargedRuntimeCleanup)
//     take; currentBackend's shorter span would leave the copy racing the
//     clear (Codex on #7616). The #7590 sweep's keep set.
//
// owesNoRuntimeTeardownLocked is deliberately NOT in this allowlist: it takes the
// backend pointer its caller already read under i.mu as an argument and never
// reads Instance.backend itself, so this scan cannot match it. That is the point
// of the parameter: the receiver-style predecessor re-acquired i.mu.RLock from
// inside the locked snapshot path (toInstanceDataLocked), which sync.RWMutex's
// non-reentrancy turned into a permanent wedge. A helper that cannot reach the
// field cannot re-enter the mutex, so a snapshot taken under the write lock can
// no longer self-deadlock; if a future helper reintroduces a bare i.backend read
// under the lock, this scan flags it.
var backendReadersUnderLock = map[string]bool{
	"currentBackend":                true,
	"capabilitiesLocked":            true,
	"SetBackend":                    true,
	"bindProvisionResult":           true,
	"retainProvisionResultCleanup":  true,
	"AgentServer":                   true,
	"agentServerLocked":             true,
	"reprovisionRemote":             true,
	"reprovisionRemoteWith":         true,
	"reprovisionRemoteOpts":         true,
	"resetRemoteRuntime":            true,
	"clearDischargedRuntimeCleanup": true,
	"toInstanceDataLocked":          true,
	"previewTabSnapshotByID":        true,
	"FromInstanceData":              true,
	"fromInstanceDataWithContext":   true, // the same constructor body; FromInstanceData and FromInstanceDataWithContext delegate to it (#6446, #8861)
	"ReattachSandbox":               true,
	"RemoteRuntimeUnbound":          true,
	"PushCredentialPlacement":       true,
	"RuntimeMachine":                true,
	"recordReprovisionPlacement":    true,
	"DockerStagingDirClaim":         true,
	// hookRunFacts / rebindHookTransport (#5571 W11) read i.backend inside the
	// same i.mu.RLock section that snapshots the fields beside it (the
	// provisioner whose env the hook script needs; the teardown and flag set
	// bindProvisionResult re-consumes), so the read and its companions stay
	// consistent — the PushCredentialPlacement shape.
	"hookRunFacts":        true,
	"rebindHookTransport": true,
	// reattachSandbox (#5571 W11) — the resume path's internal entry — reads
	// i.backend only inside stillCurrentLocked, the row-identity re-check it
	// calls under i.mu twice (RLock before the orphan sweep, Lock when
	// binding): the ReattachSandbox shape, on the path that bypasses its
	// paused-row refusal.
	"reattachSandbox": true,
	// HookRuntimeUnbound / setHostWakeFailureLocked (#8339) read i.backend under
	// i.mu beside the fields they answer for: the unbound-runtime flags, and the
	// wake failure mirrored onto that backend's transport.
	"HookRuntimeUnbound":       true,
	"setHostWakeFailureLocked": true,
	// sandboxRuntimeUnboundLocked (#5571 W1.6) is the ssh/sandbox twin of
	// HookRuntimeUnbound; its callers hold i.mu.
	"sandboxRuntimeUnboundLocked": true,
	// moveBackTeardownRefusalLocked (#8656) reads i.backend for its cleanup
	// record beside i.runtimeTeardown, under the i.mu its callers hold
	// (MoveBackTeardownRefusal's RLock, and toInstanceDataLocked's through
	// moveToLocked), so the record and the teardown answer for one runtime.
	"moveBackTeardownRefusalLocked": true,
	// moveToLocked (#8656) is InstanceData.MoveTo's projection: it reads
	// i.backend inside toInstanceDataLocked, under the i.mu that caller holds,
	// beside the lifecycle view it is judged with.
	"moveToLocked": true,
}

// TestBackendFieldIsOnlyReadUnderLock is a source-level guard for #2096/#2165.
//
// That fix routed every delegating method (Start, Recover, Respawn, …) through
// currentBackend() so the pointer read is synchronized against a restore
// rebinding it. Nothing enforced the rule afterwards: the constraint lived in a
// doc comment, and the accompanying race tests only exercise Capabilities() and
// LifecycleView(). A new delegating method that reads i.backend bare therefore
// compiles, passes -race (the racing write only happens during a concurrent
// re-provision, which no unit test drives for it), and reads as correct.
//
// That is exactly how it regressed: rebasing the #2013 handoff work onto the
// #2165 fix merged cleanly — the two touched different lines — and reintroduced
// a bare read in Instance.SwapAgent. Only a rule that scans the source can catch
// a method that was written before the constraint existed.
//
// The check is deliberately syntactic and package-scoped: it asks "who names
// this field", which is the whole question, without needing type resolution.
func TestBackendFieldIsOnlyReadUnderLock(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, sources, "no sources found — is the test running outside the package dir?")

	fset := token.NewFileSet()
	seen := 0
	for _, src := range sources {
		if strings.HasSuffix(src, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, src, nil, 0)
		require.NoError(t, err, "parse %s", src)

		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "backend" {
					return true
				}
				if _, ok := sel.X.(*ast.Ident); !ok {
					return true
				}
				seen++
				assert.True(t, backendReadersUnderLock[fn.Name.Name],
					"%s reads the Instance.backend field directly, but only the "+
						"synchronized accessors may (#2096). Call i.currentBackend() "+
						"instead, or — if this genuinely runs under i.mu — add it to "+
						"backendReadersUnderLock with the reason.",
					fset.Position(sel.Pos()))
				return true
			})
		}
	}

	// Guard the guard: if the field is ever renamed, the scan above silently
	// matches nothing and this test passes vacuously forever.
	assert.NotZero(t, seen, "found no reads of Instance.backend at all — the field "+
		"was probably renamed, which makes this test vacuous")
}

package tmux

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/internal/proctree"
)

// deadPaneServerProof answers, for one dead-pane row, the server identity the
// verdict may rely on: the row's own server fields completed with the socket,
// StartID and namespace proofs resolveServerIdentity adds — or an
// unresolvable identity when the named server cannot be proven to still be
// the same live instance. A live pid behind an unreaped dead-pane row is a
// determinate reuse or foreign verdict only under a proven server; anything
// less fails closed to errDeadPaneOwnershipAmbiguous (#8032).
type deadPaneServerProof func(row paneRow) ServerIdentity

// deadPaneServerProbeFormat is the corroboration read the dead-pane verdict
// pays, once per capture and only when a verdict needs it. pid, session id
// and the session-env generation all lead because the socket path is
// free-form text — only the last field may hold spaces (#7581 item 1).
const deadPaneServerProbeFormat = "#{pid} #{session_id} #{" + EnvMarkerGeneration + "} #{socket_path}"

// deadPaneServerProver lazily resolves and caches the server identities dead
// pane rows claim, so a capture pays one bounded read no matter how many rows
// name the same server — and pays nothing at all on captures with no row
// whose verdict needs the proof (#8032 item 5). The read answers the server's
// own report of its identity: pid, session id, the session-env generation and
// the socket path. An answer whose pid, session id or generation does not
// match the row's never merges — the row keeps its socket-less identity,
// which resolveServerIdentity cannot prove, so the verdict refuses.
func deadPaneServerProver(read func(budget time.Duration) (pid int, sessionID, generation, socketPath string, err error), budget func() time.Duration) deadPaneServerProof {
	var (
		mu       sync.Mutex
		resolved = map[int]ServerIdentity{}
	)
	return func(row paneRow) ServerIdentity {
		id := row.server
		if id.PID <= 0 || id.Socket != "" {
			return id
		}
		mu.Lock()
		defer mu.Unlock()
		if cached, ok := resolved[row.server.PID]; ok {
			return cached
		}
		pid, sid, gen, sock, err := read(budget())
		if err == nil && pid == id.PID && sid == id.SessionID &&
			(row.generation == "" || gen == row.generation) {
			id.Socket = sock
		}
		id = resolveServerIdentity(id, budget())
		resolved[row.server.PID] = id
		return id
	}
}

// deadPaneServerStillSameInstance reports whether the server a dead-pane row
// names is corroborated as the same live instance — the instance the
// snapshot's process table recorded at the named pid when the row was
// produced, not merely some tmux process holding that pid now: the snapshot
// must still show the pid, its StartID must equal the one the resolve then
// proves, and that instance must still be alive. pid, session id and
// generation corroborate the server's ANSWER; the StartID tie corroborates
// the INSTANCE — a pid the kernel reissued to a new server reproduces the
// answer's fields but cannot reproduce the snapshot's record of the process
// that produced the row (#8032). Anything less is not a verdict the capture
// may act on, and a snapshot that cannot show the instance pays no probe at
// all.
func deadPaneServerStillSameInstance(snap map[int]proctree.Process, prove deadPaneServerProof, row paneRow) bool {
	if prove == nil || row.server.PID <= 0 {
		return false
	}
	recorded, ok := snap[row.server.PID]
	if !ok || recorded.StartID == 0 {
		return false
	}
	id := prove(row)
	if id.PID != row.server.PID || id.StartID == 0 || id.StartID != recorded.StartID {
		return false
	}
	// The resolve answered at its own instant; a server that died since is a
	// different instance already, so the liveness check is a fresh read, not
	// the cached resolution.
	return processInstanceAlive(id.PID, id.StartID)
}

// deadPaneServerProbeForWithin is the capture path's corroborated
// display-message -p read: one bounded round trip answering the server's pid,
// the session's id, its stamped generation and the socket path, aimed at the
// session target the row came from and pinned to the same socket the listing
// used. It is a var seam so tests observe the read and its budget
// (#7581 item 4).
var deadPaneServerProbeForWithin = func(cmdExec cmd.Executor, socket, sanitizedName string, budget time.Duration) (pid int, sessionID, generation, socketPath string, err error) {
	ctx, cancel := tmuxTimeoutContextWithin(budget)
	defer cancel()
	out, err := outputTmuxBoundedWith(ctx, cmdExec, socketTmuxArgs(socket,
		"display-message", "-p", "-t", ExactTarget(sanitizedName), deadPaneServerProbeFormat)...)
	if err != nil {
		return 0, "", "", "", err
	}
	return parseDeadPaneServerProbeReply(string(out))
}

// parseDeadPaneServerProbeReply reads the probe's "pid sid gen /socket/path"
// reply. pid, session id and generation cannot contain spaces; the socket
// path can, so the last field takes everything after the generation — its
// leading slash is the delimiter's own first byte (#7581 item 1).
func parseDeadPaneServerProbeReply(output string) (pid int, sessionID, generation, socketPath string, err error) {
	trimmed := strings.TrimSuffix(output, "\n")
	pidRaw, rest, ok := strings.Cut(trimmed, " ")
	if !ok {
		return 0, "", "", "", fmt.Errorf("malformed dead-pane server probe reply %q", trimmed)
	}
	sessionID, rest, ok = strings.Cut(rest, " ")
	if !ok {
		return 0, "", "", "", fmt.Errorf("malformed dead-pane server probe reply %q", trimmed)
	}
	generation, pathRest, ok := strings.Cut(rest, " /")
	if !ok {
		return 0, "", "", "", fmt.Errorf("malformed dead-pane server probe reply %q", trimmed)
	}
	socketPath = "/" + pathRest
	pid, err = strconv.Atoi(pidRaw)
	if err != nil {
		return 0, "", "", "", fmt.Errorf("malformed dead-pane server probe reply %q", trimmed)
	}
	return pid, sessionID, generation, socketPath, nil
}

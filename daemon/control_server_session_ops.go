package daemon

import (
	"context"

	"github.com/sachiniyer/agent-factory/session"
)

func (s *controlServer) archiveSession(ctx context.Context, req *ArchiveSessionRequest, resp *ArchiveSessionResponse) error {
	return s.archiveSessionGuarded(ctx, req, resp, nil)
}

// archiveSessionGuarded is archiveSession with an optional guard evaluated inside
// the archive fence (see sessionTeardownGuard).
func (s *controlServer) archiveSessionGuarded(ctx context.Context, req *ArchiveSessionRequest, resp *ArchiveSessionResponse, guard sessionTeardownGuard) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	// The `af sessions archive --self` caller this issue is about (#5182):
	// register the kernel-verified requester before its own pane tree is
	// reaped, and unregister when the reply is on the wire. The registration
	// carries THIS teardown's targets, so the exemption cannot reach another
	// session's reap (#7754); the archive re-derives that set under the
	// session's op-lock, from the claim it actually takes, through
	// track.register (#7760).
	track := s.trackTeardownRequester(ctx, req, s.manager.teardownTargetsForSession(req.ID, req.Title, req.RepoID))
	defer track.release()
	if err := validateRPCRepoID(req.RepoID); err != nil {
		return err
	}
	// ArchiveSession resolves the target (id-first, erroring on a stale/missing id),
	// commits it, and publishes the full projection inside its operation lock. That
	// keeps lifecycle event order identical to operation order (#2680).
	archivedPath, archived, err := s.manager.archiveSessionGuarded(*req, guard, track.register)
	if !resp.record(err) {
		return err
	}
	resp.OK = true
	resp.ArchivedPath = archivedPath
	resp.ArchivedWorkspace = archived.ArchivedWorkspace
	// The row the clients should see afterwards (#8260): the committed
	// post-archive projection, narrowed like every other RPC row return
	// (#6972) — and like the snapshot paths for a sandbox caller, which is
	// applied in archiveSessionScoped.
	resp.Instance = archived.ForClients()
	return nil
}

// SendPrompt is the net/rpc entrypoint. net/rpc carries no per-call context,
// so the call's context ends with its control connection: the connection's
// pendingReplies drain the moment its read loop sees the client gone, which
// ends a held send before it sends anything (#8669). The HTTP route passes its
// request context instead.
func (s *controlServer) SendPrompt(req SendPromptRequest, resp *SendPromptResponse) error {
	ctx := context.Background()
	if s.pendingReplies != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		key := new(byte) // a distinct pointer, never another call's argv
		s.pendingReplies.addFor(key, cancel)
		defer s.pendingReplies.releaseFor(key)
	}
	return s.sendPrompt(ctx, req, resp, nil)
}

// sendPrompt is SendPrompt with an optional send guard evaluated under the
// target's op lock on the instance the send reaches (see sendPromptGuarded).
// A refused send is held only while ctx lives (sendPromptHeld).
func (s *controlServer) sendPrompt(ctx context.Context, req SendPromptRequest, resp *SendPromptResponse, guard func(*session.Instance, string) error) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	if err := validateRPCRepoID(req.RepoID); err != nil {
		return err
	}
	status, err := s.manager.sendPromptHeld(ctx, req, guard)
	if err != nil {
		return err
	}
	resp.OK = true
	resp.Status = status
	return nil
}

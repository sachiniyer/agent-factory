package daemon

import (
	"context"
	"fmt"

	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/session"
)

// MoveSnapshot snapshots this server's workspace for a move back to local
// (#8656): the driving daemon has stopped the agent, takes the snapshot here,
// then fetches the bundle from /v1/agent/move-bundle. The bundle sits in the
// session dir, so it goes with the sandbox. metadata_only is the recheck before
// the commit: no bundle written, the first one kept.
func (hs *headlessServer) MoveSnapshot(ctx context.Context, req session.MoveSnapshotRequest, resp *session.MoveSnapshotResponse) error {
	if hs.inst == nil {
		return fmt.Errorf("this agent-server has no workspace")
	}
	dir, err := runtimetoken.SessionDir()
	if err != nil {
		return err
	}
	r, err := hs.moveSnaps.Take(ctx, hs.inst.GetWorktreePath(), hs.inst.Path, hs.inst.GetBranch(), dir, req.MetadataOnly)
	if err != nil {
		return err
	}
	*resp = r
	return nil
}

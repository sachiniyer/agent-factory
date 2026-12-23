package session

import (
	"time"

	"github.com/sachiniyer/agent-factory/move"
)

// MoveRecord is the durable state of a backend move (`af sessions handoff
// --backend`, #8656). It is written before each effect it guards, so a
// restarted daemon finishes or undoes the move from it (move.Recover), and it is
// cleared once the move has committed and released its source.
type MoveRecord struct {
	// To is the backend the session is moving to (a BackendType value).
	To string `json:"to"`
	// Phase is how far the move got.
	Phase move.Phase `json:"phase"`
	// StartedAt is when the move began.
	StartedAt time.Time `json:"started_at"`
}

func cloneMoveRecord(r *MoveRecord) *MoveRecord {
	if r == nil {
		return nil
	}
	c := *r
	return &c
}

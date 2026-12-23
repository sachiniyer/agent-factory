package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/sachiniyer/agent-factory/quota"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// carriedWorkScanLimit bounds how much of a carried conversation's tail the
// did-work check reads. A tail past it is not judged; it counts as work.
const carriedWorkScanLimit = 64 << 20

// carriedTailWork reports whether the records path holds past offset include
// work by the agent — so the conversation there has turns the source lacks
// (#8714 review). It returns "" when the tail holds none, and otherwise why it
// counts as work: a record the agent produced, a record af cannot read, a
// record type af does not know, or a tail too long to judge. Losing turns is
// the worse mistake, so anything af cannot place counts as work.
//
// Claude (#8714 review, from the record types of a long, often-resumed real
// transcript): every reply and every tool call is a served assistant record
// (quota.ParseClaudeTurnLine's shape: a real model, no API error), so that is
// the work. An assistant record that was not served — Claude's own synthetic
// records, a usage-limit or authentication failure, any API error — is the
// API's answer, not the agent's, and is not work; nor is any other record
// type, of which Claude writes many for its own bookkeeping (user, system,
// attachment, mode, queue-operation, file-history-snapshot, …). Two shapes
// still count as work: a line af cannot parse, and a record of another type
// whose message.role is "assistant".
//
// Codex, from the rollout envelope af's readers parse: response_item model
// output — an assistant message, a tool call or its output, reasoning — and
// the agent_message and agent_reasoning events are work; the session_meta
// header, turn_context settings, user and developer messages and the
// token_count and user_message events are not, and any other type counts as
// work. So af's own notice with no reply is not work for either agent.
func carriedTailWork(agent, path string, offset int64) string {
	file, err := os.Open(path)
	if err != nil {
		return err.Error()
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return err.Error()
	}
	tail, err := io.ReadAll(io.LimitReader(file, carriedWorkScanLimit+1))
	switch {
	case err != nil:
		return err.Error()
	case len(tail) > carriedWorkScanLimit:
		return "its tail is too long to judge"
	}
	lines := bytes.Split(tail, []byte{'\n'})
	if last := lines[len(lines)-1]; len(bytes.TrimSpace(last)) > 0 {
		return "it ends in a record still being written"
	}
	for _, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if why := carriedRecordWork(agent, line); why != "" {
			return why
		}
	}
	return ""
}

// carriedWorkTook is carriedRecordWork's verdict on a record the agent was
// served: a reply, a tool call or reasoning. Its other verdicts are records
// af cannot place.
const carriedWorkTook = "the agent took a turn there"

// carriedRecordWork is carriedTailWork's verdict on one record.
func carriedRecordWork(agent string, line []byte) string {
	var rec struct {
		Type              string          `json:"type"`
		APIError          json.RawMessage `json:"apiError"`
		IsAPIErrorMessage bool            `json:"isApiErrorMessage"`
		Message           struct {
			Role  string `json:"role"`
			Model string `json:"model"`
		} `json:"message"`
		Payload struct {
			Type string `json:"type"`
			Role string `json:"role"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(line, &rec); err != nil {
		return "it holds a record af cannot read"
	}
	const took = carriedWorkTook
	switch agent {
	case tmux.ProgramClaude:
		switch {
		case rec.Type == "assistant":
			// ParseClaudeTurnLine also needs a timestamp to order a turn; a
			// served record without one is still the agent's reply.
			unserved := rec.Message.Model == "" || rec.Message.Model == "<synthetic>" || rec.IsAPIErrorMessage ||
				(len(rec.APIError) > 0 && string(rec.APIError) != "null")
			if _, served := quota.ParseClaudeTurnLine(line); served || !unserved {
				return took
			}
		case rec.Message.Role == "assistant":
			return fmt.Sprintf("it holds a %q record with an assistant message", rec.Type)
		}
		return ""
	case tmux.ProgramCodex:
		switch {
		case rec.Type == "session_meta" || rec.Type == "turn_context":
			return ""
		case rec.Type == "event_msg" && (rec.Payload.Type == "token_count" || rec.Payload.Type == "user_message"):
			return ""
		case rec.Type == "event_msg" && (rec.Payload.Type == "agent_message" || rec.Payload.Type == "agent_reasoning"):
			return took
		case rec.Type == "response_item" && rec.Payload.Type == "message":
			switch rec.Payload.Role {
			case "user", "developer":
				return ""
			case "assistant":
				return took
			}
		case rec.Type == "response_item" && rec.Payload.Type != "":
			return took
		}
	}
	return fmt.Sprintf("it holds a %s record af does not know (%q)", agent, rec.Type)
}

// codexForkBaseThread is the thread a Codex rollout's session_meta
// history_base names — the parent whose prefix a paginated fork continues —
// or "" when it names none.
func codexForkBaseThread(path string) (string, error) {
	rec, err := readCodexRolloutFirstLine(path)
	if err != nil {
		return "", err
	}
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			HistoryBase *struct {
				ThreadID string `json:"thread_id"`
			} `json:"history_base"`
		} `json:"payload"`
	}
	if json.Unmarshal(rec.line, &meta) != nil || meta.Type != "session_meta" || meta.Payload.HistoryBase == nil {
		return "", nil
	}
	return meta.Payload.HistoryBase.ThreadID, nil
}

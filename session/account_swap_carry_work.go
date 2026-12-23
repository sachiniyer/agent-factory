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
// The record types are the ones af's own readers parse. Claude: a served
// assistant turn (quota.ParseClaudeTurnLine) is work; a usage-limit refusal
// (quota.ParseClaudeLimitRecordLine) and user, summary, system and relocated
// records are not. Codex: response_item model output — an assistant message,
// a tool call or its output, reasoning — and the agent_message and
// agent_reasoning events are work; the session_meta header, turn_context
// settings, user and developer messages and the token_count and user_message
// events are not. So af's own notice with no reply is not work.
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

// carriedRecordWork is carriedTailWork's verdict on one record.
func carriedRecordWork(agent string, line []byte) string {
	var rec struct {
		Type    string `json:"type"`
		Payload struct {
			Type string `json:"type"`
			Role string `json:"role"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(line, &rec); err != nil {
		return "it holds a record af cannot read"
	}
	unknown := fmt.Sprintf("it holds a %s record af does not know (%q)", agent, rec.Type)
	switch agent {
	case tmux.ProgramClaude:
		switch rec.Type {
		case "user", "summary", "system", "relocated":
			return ""
		case "assistant":
			if _, served := quota.ParseClaudeTurnLine(line); served {
				return "the agent took a turn there"
			}
			if verdict, _ := quota.ParseClaudeLimitRecordLine(line); verdict != quota.ClaudeLimitAbsent {
				return ""
			}
		}
		return unknown
	case tmux.ProgramCodex:
		switch {
		case rec.Type == "session_meta" || rec.Type == "turn_context":
			return ""
		case rec.Type == "event_msg" && (rec.Payload.Type == "token_count" || rec.Payload.Type == "user_message"):
			return ""
		case rec.Type == "event_msg" && (rec.Payload.Type == "agent_message" || rec.Payload.Type == "agent_reasoning"):
			return "the agent took a turn there"
		case rec.Type == "response_item" && rec.Payload.Type == "message":
			switch rec.Payload.Role {
			case "user", "developer":
				return ""
			case "assistant":
				return "the agent took a turn there"
			}
		case rec.Type == "response_item" && rec.Payload.Type != "":
			return "the agent took a turn there"
		}
		return unknown
	}
	return unknown
}

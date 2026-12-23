package session

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	"github.com/sachiniyer/agent-factory/log"
)

// claudeRecordedVerdict is judgeClaudeRecorded's answer about a recorded
// Claude conversation.
type claudeRecordedVerdict int

const (
	// claudeRecordedCurrent: no other conversation in the worktree is newer.
	claudeRecordedCurrent claudeRecordedVerdict = iota
	// claudeRecordedStale: another conversation in the worktree is newer, so
	// the user moved on from the recorded one (a /clear, say).
	claudeRecordedStale
	// claudeRecordedCopies: a copy of the recorded conversation under another
	// spelling is newer than the copy the caller is bound to.
	claudeRecordedCopies
	// claudeRecordedMissing: no copy of the recorded conversation is there.
	claudeRecordedMissing
	// claudeRecordedUnlisted: a spelling's project directory could not be
	// listed, so what it holds is unknown.
	claudeRecordedUnlisted
	// claudeRecordedUncorrelated: a newer conversation names no directory af
	// can read, so whether it is this worktree's is unknown (#7208).
	claudeRecordedUncorrelated
	// claudeRecordedFiledUnlisted: a spelling could not be listed, but one af
	// could list files the recorded conversation, so it exists; whether it is
	// still the newest is unknown (#7221 review R5).
	claudeRecordedFiledUnlisted
	// claudeRecordedUnlooked: a newer copy of the recorded conversation under
	// another spelling could not be compared with the bound one, a read that
	// did not answer or failed (#7383), so whether the bound copy still holds
	// every byte of it is unknown.
	claudeRecordedUnlooked
	// claudeRecordedVerdicts counts the verdicts above. A new verdict goes
	// before it, and TestEveryClaudeRecordedVerdictMapsToALaunch requires
	// recordedClaudeLaunchFor to map it.
	claudeRecordedVerdicts
)

// judgeClaudeRecorded is the one staleness rule for a recorded Claude
// conversation, shared by the account swap's carry and the restore guard: is
// conversation id still the newest one in the worktree? The worktree's
// conversations are every one filed in configDir under any project directory
// in projects, the spellings claudeProjectCandidates names for it (#7177),
// whose recorded cwd is launchDir (#7208): a project directory can hold
// another directory's conversations under a colliding name, and a newer one
// of those says nothing about this worktree. Newer is by modification time,
// strictly: the live runtime appends to the conversation it is in.
//
// bound, relative to configDir, is the project directory whose copy of the
// conversation the caller would use, as a carry copies one file. "" judges
// the newest copy under any spelling, which is the one a resume by id
// continues.
//
// since, when set, is when Claude itself reported from the pane that it is on
// id (#8670): another conversation last written no later than that is the one
// the pane left, not one it moved to, so only a later write counts against id.
func judgeClaudeRecorded(configDir string, projects []string, launchDir, id, bound string, since time.Time) claudeRecordedVerdict {
	transcripts, err := claudeWorktreeTranscripts(configDir, projects)
	if err != nil {
		// What an unlistable spelling holds is unknown, but the recorded
		// conversation may be filed under one af could list.
		for _, transcript := range transcripts {
			if strings.EqualFold(transcript.id, id) {
				return claudeRecordedFiledUnlisted
			}
		}
		return claudeRecordedUnlisted
	}
	boundDir := ""
	if bound != "" {
		boundDir = filepath.Join(configDir, bound)
	}
	var recorded *claudeTranscript
	for idx := range transcripts {
		transcript := &transcripts[idx]
		if !strings.EqualFold(transcript.id, id) {
			continue
		}
		switch {
		case boundDir != "":
			if transcript.dir == boundDir {
				recorded = transcript
			}
		case recorded == nil || transcript.modTime.After(recorded.modTime):
			recorded = transcript
		}
	}
	if recorded == nil {
		return claudeRecordedMissing
	}
	copies, stale, uncorrelated, unlooked := false, false, false, false
	for _, other := range transcripts {
		if unlooked {
			// The first comparison that did not answer settles it: the rest
			// are on the same mount (#7389 review R2).
			break
		}
		if !other.modTime.After(recorded.modTime) {
			continue
		}
		if other.dir != recorded.dir && strings.EqualFold(other.id, recorded.id) {
			// A newer copy the judged one still holds every byte of brings no
			// turn it lacks; only one that adds or diverges does.
			switch extends, err := claudeTranscriptExtends(*recorded, other); {
			case err != nil:
				unlooked = true
			case !extends:
				copies = true
			}
			continue
		}
		if stale || !other.modTime.After(since) {
			// Settled for another conversation, or written before Claude
			// reported the pane on id; only a copy, above, can still change
			// the answer, so no further transcript is read for it.
			continue
		}
		// Newer is never the recorded file itself, so a newer file in its own
		// directory, or under another id, is another conversation: this
		// worktree's only if its transcript records this launch directory.
		switch claudeTranscriptOwnership(other, launchDir) {
		case claudeOwnedHere:
			stale = true
		case claudeOwnershipUnknown:
			uncorrelated = true
		}
	}
	// A copy the judged one lacks turns of is a fact about the id itself, so it
	// outranks what a newer conversation says: a caller that disregards newer
	// conversations (an in-place carry, #7227) must still refuse it (Codex
	// review of #7228).
	switch {
	case copies:
		return claudeRecordedCopies
	case unlooked:
		// Like copies, a fact about the id itself that af could not settle.
		return claudeRecordedUnlooked
	case stale:
		return claudeRecordedStale
	case uncorrelated:
		return claudeRecordedUncorrelated
	}
	return claudeRecordedCurrent
}

// claudeCarryStaleness is a Claude carry's staleness check: whether the copy
// of conversation id the carry would take, transcript (relative to configDir,
// under one of projects), is still the newest conversation in the worktree.
// The carry binds the copy that holds every other one (locateClaude), so a
// newer copy under another spelling means Claude wrote it while af planned:
// that refuses too, rather than carry a copy without the latest turns.
// newerCounts says whether a newer conversation in launchDir is evidence that
// the session moved on (conversationCarry.newerCounts, #7227): where it is
// not, a newer or unattributable conversation refuses nothing, and only the
// verdicts about the id itself (missing, copies, unlisted) do. It is asked
// only for a verdict that reads it, as recordedClaudeLaunchFor asks its
// evidence: answering it resolves the worktree, so a check with nothing newer
// to judge does not spend a bound on it (#7278 review R2). since is when the
// pane's own Claude reported it is on id (claudeHookObservedSince), or zero:
// a conversation last written before then is no evidence of a move.
func claudeCarryStaleness(configDir string, projects []string, launchDir, transcript, id string, since time.Time, newerCounts func() bool) string {
	switch judgeClaudeRecorded(configDir, projects, launchDir, id, filepath.Dir(transcript), since) {
	case claudeRecordedUnlisted, claudeRecordedFiledUnlisted:
		return carryTranscriptsUnlistedReason
	case claudeRecordedUncorrelated:
		if newerCounts() {
			return carryUncorrelatedReason
		}
	case claudeRecordedMissing:
		return carryTranscriptMissingReason
	case claudeRecordedStale:
		if newerCounts() {
			return staleCarryReason
		}
	case claudeRecordedCopies:
		return carryTranscriptCopiesReason
	case claudeRecordedUnlooked:
		// About the id itself, so whatever a newer conversation would mean.
		return carryUnlookedReason
	}
	return ""
}

// unfiledRecordedClaudeReason is why a launch starts Claude on its recorded id
// rather than resuming it (recordedClaudeDecline): a clause, as the other
// decline reasons are.
const unfiledRecordedClaudeReason = "its store holds no transcript for it " +
	"(Claude files a conversation only on its first entry, and deletes old ones), so Claude starts on that id instead of resuming it"

// blindResumeUnverifiedReason is why a launch resumed a recorded id without a
// listing's verdict — the store af could name would not answer — and
// blindUnnameableResumeReason the same when af cannot even name the store.
// Each is a clause, as the other decline reasons are; neither is a refusal —
// the launch still resumes the recorded id, and the notice says it was not
// verified (#7596, #7600).
const blindResumeUnverifiedReason = "its transcript store could not be listed"
const blindUnnameableResumeReason = "its transcript store could not be named"

// newerUnattributedClaudeReason is why a resume of the recorded id in a
// directory af does not own is unverified: Claude has no follow, so a
// conversation the pane moved to is never recorded, and there a newer one may
// equally be a sibling's (#8670). A clause, as the reasons above are.
const newerUnattributedClaudeReason = "a newer Claude conversation in its working directory may be the one its pane was last in, " +
	"and af cannot tell whether it is this session's or another process's in that shared directory"

// recordedClaudeVerdict is judgeRecordedClaude's answer about launching a
// recorded Claude id.
type recordedClaudeVerdict int

const (
	// recordedClaudeBlind: the store cannot be named or a spelling cannot be
	// listed, which says nothing about the id. Each caller keeps what it did
	// before it could look.
	recordedClaudeBlind recordedClaudeVerdict = iota
	// recordedClaudeResume: the id is filed, and no newer conversation is
	// evidence that this session moved on from it.
	recordedClaudeResume
	// recordedClaudeStartOn: the store listed cleanly and holds no transcript
	// for the id. Claude never filed it (it files lazily) or its retention
	// deleted it, and --resume of it exits at launch: start Claude on it.
	recordedClaudeStartOn
	// recordedClaudeAbandoned: a newer conversation is evidence this session
	// moved on (a /clear), and resuming would continue a thread the user left.
	recordedClaudeAbandoned
	// recordedClaudeResumeUnattributed: the id is filed and resumed, but a
	// newer conversation in the launch directory may be the one the pane moved
	// to; in a directory af does not own it may equally be a sibling's, so af
	// cannot tell and says so (#8670).
	recordedClaudeResumeUnattributed
)

// judgeRecordedClaude is the one rule for launching a recorded Claude id
// (#7215): restore, Recover, the adopted sandbox relaunch, a first launch's
// record pin and a committed account swap's re-launch all judge the id by it,
// from one listing of the store the launch writes (claudeStoreFor,
// judgeClaudeRecorded) and through one ownership gate. A newer conversation is
// evidence only in a worktree af created for this session alone, where Claude
// actually runs (newerConversationIsEvidence). In the user's own checkout, an
// in-place row or an adopted worktree, a sibling files there too, so it says
// nothing about this session (#7209 review R1, #7216 review R1).
func (i *Instance) judgeRecordedClaude(program, workDir, id string) (recordedClaudeVerdict, int) {
	configDir, launchDir, err := i.claudeStoreFor(program, workDir)
	if err != nil || strings.TrimSpace(configDir) == "" || strings.TrimSpace(launchDir) == "" {
		return recordedClaudeBlind, 0
	}
	projects, complete := claudeProjectSpellings(launchDir)
	verdict := judgeClaudeRecorded(configDir, projects, launchDir, id, "", i.claudeHookObservedAt(id))
	if !complete && verdict == claudeRecordedStale {
		// A listing that missed a spelling can hide a newer copy of the id
		// itself, so a newer conversation it found is no evidence the session
		// moved on: at most uncorrelated, which resumes, as Missing defers to
		// claudeRecordedAnywhere below (#7286).
		verdict = claudeRecordedUncorrelated
	}
	if verdict == claudeRecordedMissing {
		account, _ := i.AccountSelection()
		verdict = claudeRecordedAnywhere(configDir, strings.TrimSpace(account) != "", id)
	}
	launch, ok := recordedClaudeLaunchFor(verdict, func() bool { return i.newerConversationIsEvidence(launchDir) })
	if !ok {
		log.ErrorLog.Printf("session %q: recorded claude conversation %s: verdict %d maps to no launch; resuming it", i.Title, id, verdict)
	}
	if launch == recordedClaudeResumeUnattributed && !i.claudeHookObservedAt(id).IsZero() {
		// The pane's own Claude reported it is on id (#8670), and a move of
		// that pane would have been reported too: the newer conversation in
		// this shared directory is another process's, so the resume is the
		// pane's own and needs no notice.
		launch = recordedClaudeResume
	}
	return launch, len(projects)
}

// claudeHookObservedAt is when Claude reported the pane on id, if the tab's
// record is that report (#8670), and the zero time otherwise.
func (i *Instance) claudeHookObservedAt(id string) time.Time {
	return claudeHookObservedSince(i.AgentConversation(), id)
}

// claudeHookObservedSince is when Claude reported the pane on id, if conv is
// that report (#8670), and the zero time otherwise.
func claudeHookObservedSince(conv AgentConversationData, id string) time.Time {
	if conv.CaptureKind != ConversationCaptureClaudeHook || !strings.EqualFold(conv.ID, id) {
		return time.Time{}
	}
	return conv.CapturedAt
}

// recordedClaudeLaunchFor maps each judgeClaudeRecorded verdict to the launch
// it means, explicitly (#7217 review R2). Only a look that could not list is
// blind, and a verdict that found the id's transcript never starts on the id:
// Claude refuses --session-id for an id it holds a transcript for. evidence
// says whether a newer conversation shows this session moved on. ok is false
// for a verdict this does not name, which the verdict enumeration test
// forbids; its answer then is a resume, which never starts on a filed id.
func recordedClaudeLaunchFor(verdict claudeRecordedVerdict, evidence func() bool) (recordedClaudeVerdict, bool) {
	switch verdict {
	case claudeRecordedUnlisted:
		return recordedClaudeBlind, true
	case claudeRecordedMissing:
		return recordedClaudeStartOn, true
	case claudeRecordedCurrent, claudeRecordedCopies, claudeRecordedUnlooked:
		return recordedClaudeResume, true
	case claudeRecordedUncorrelated, claudeRecordedFiledUnlisted:
		// The id is filed, and nothing shows the session moved on from it: a
		// newer conversation names no directory af can read (#7208), or a
		// spelling could not be listed beside one that files it (#7221
		// review R5).
		return recordedClaudeResume, true
	case claudeRecordedStale:
		if evidence() {
			return recordedClaudeAbandoned, true
		}
		return recordedClaudeResumeUnattributed, true
	}
	return recordedClaudeResume, false
}

// claudeRecordedAnywhere is whether a Claude store the launch can read holds an
// id the worktree's own project directories do not (#7217 review R4, Codex P1
// and P2). Claude's --resume <id> looks in the current project, its git
// worktrees, and then every other project in its store, while its --session-id
// in-use check reads only <store>/projects/<name(cwd)>/<id>.jsonl. So a
// transcript under another project (a worktree restored to a new path, as
// RestoreWorktreePath's collision suffix or an archive move leaves it) is
// filed: starting on the id would fork a fresh conversation and drop its
// history, where --resume finds it.
//
// Which stores count depends on who chose the pane's store. An account-scoped
// row's pane runs with CLAUDE_CONFIG_DIR set to the account's directory by af
// itself, so only that store, every project of it, says anything: a copy in an
// unrelated root is one the pane cannot resume. A row with no account runs
// with whatever the environment gives it, so every store af can name counts:
// its own, the daemon's CLAUDE_CONFIG_DIR and $HOME/.claude. A copy in any
// project of any counted store resumes; a store af cannot fully look in, a
// bounded listing that did not answer included, is a look that did not
// happen; only an id no counted project holds is Missing, and started on.
func claudeRecordedAnywhere(primary string, scoped bool, id string) claudeRecordedVerdict {
	stores := []string{primary}
	if !scoped {
		stores = append(stores, otherClaudeStores(primary)...)
	}
	for _, store := range stores {
		held, looked := claudeStoreHoldsID(store, id)
		if !looked {
			return claudeRecordedUnlisted
		}
		if held {
			return claudeRecordedCurrent
		}
	}
	return claudeRecordedMissing
}

// claudeStoreHoldsID reports whether any project directory of the Claude store
// holds a transcript for id, and whether af could look in every one. Every
// read is bounded (fsprobe, #7212): a store on a wedged mount is a look that
// did not happen, never a store that holds nothing. A store with no projects
// directory holds nothing.
func claudeStoreHoldsID(store, id string) (held, looked bool) {
	projectsDir := filepath.Join(store, "projects")
	entries, err := fsprobe.ReadDir(projectsDir)
	if os.IsNotExist(err) {
		return false, true
	}
	if err != nil {
		return false, false
	}
	names := []string{id + ".jsonl"}
	if lower := strings.ToLower(id); lower != id {
		names = append(names, lower+".jsonl")
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		for _, name := range names {
			info, err := fsprobe.Lstat(filepath.Join(projectsDir, entry.Name(), name))
			switch {
			case err == nil && info.Mode().IsRegular():
				return true, true
			case err != nil && !os.IsNotExist(err):
				return false, false
			}
		}
	}
	return false, true
}

// otherClaudeStores are the Claude config dirs af can name besides primary:
// the daemon's own CLAUDE_CONFIG_DIR, then $HOME/.claude.
func otherClaudeStores(primary string) []string {
	var stores []string
	seen := map[string]bool{filepath.Clean(primary): true}
	add := func(dir string) {
		if strings.TrimSpace(dir) == "" {
			return
		}
		dir = filepath.Clean(dir)
		if !seen[dir] {
			seen[dir] = true
			stores = append(stores, dir)
		}
	}
	add(os.Getenv("CLAUDE_CONFIG_DIR"))
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, ".claude"))
	}
	return stores
}

// recordedClaudeDecline is judgeRecordedClaude for a restore: an id to start on
// is a startsOnRecorded decline that keeps the record, an abandoned one is
// refused as #7206's restore guard refuses it, and a blind look resumes the
// recorded id as a restore always has — with a notice on the decline that
// says the resume was never verified (#7600). A blind verdict on a store af
// can name gets one more look, bounded by the deadline the first look began
// with (#7602's shared bound): the two judges together cost no more than what
// a single look of this caller's was always allowed, and a listing that only
// erred slowly answers inside it where the first look's whole bound could not
// wait.
func (i *Instance) recordedClaudeDecline(program string, conv AgentConversationData) resumeDecline {
	workDir := i.GetWorktreePath()
	lookStarted := fsprobe.FlightNow()
	verdict, spellings := i.judgeRecordedClaude(program, workDir, conv.ID)
	nameable := verdict == recordedClaudeBlind && spellings > 0
	if nameable {
		// The retry shares the deadline the first look began with (#7602's
		// bound, #7600): one look lists each spelling under its own bound
		// (claudeWorktreeTranscripts), so the pair may spend at most what a
		// single look of this caller's was always allowed — and the count
		// comes from the first look, not a second bounded resolution.
		verdict = i.rejudgeRecordedClaude(program, workDir, conv.ID,
			lookStarted.Add(fsprobe.ProbeBound()*time.Duration(spellings)))
	}
	switch verdict {
	case recordedClaudeStartOn:
		return resumeDecline{reason: unfiledRecordedClaudeReason, startsOnRecorded: true}
	case recordedClaudeAbandoned:
		return declineResume(staleCarryReason)
	case recordedClaudeResumeUnattributed:
		return resumeDecline{notice: newerUnattributedClaudeReason}
	case recordedClaudeBlind:
		// A resume af could not verify still resumes — the launch command is
		// today's, and a store that says nothing about the id refuses nothing
		// (#7600): the notice names it rather than planning a silent fresh id.
		if nameable {
			return resumeDecline{notice: blindResumeUnverifiedReason}
		}
		return resumeDecline{notice: blindUnnameableResumeReason}
	}
	return resumeDecline{}
}

// openClaudeTranscript opens the transcript at path for the staleness
// comparison's paced flight. The open is fsprobe.OpenRegular — the one guarded
// open every bounded filesystem caller shares (#7527): O_NOFOLLOW rejects a
// symlink planted at the leaf, O_NONBLOCK keeps a FIFO planted there from
// hanging the open, and a non-regular file swapped in after the listing's
// lstat is refused with *fsprobe.NonRegularError. That refusal is a look that
// did not happen (carryLookupUnlooked), so the verdict is never that the
// copies diverge. The open runs inside the flight's bound, so a planted FIFO
// is answered within the bound rather than wedging the flight's work
// goroutine in openat forever and latching its registry entry against every
// later ask (#7383). The open and the stat each get their own pace step
// (OpenRegularPaced): the flight's bound is per syscall, so a filesystem
// where each answers inside the bound but together exceed it still answers
// rather than timing out into an unverified verdict (#7527 review). The fstat
// runs through the seam the flight was handed when it began (#7539).
func openClaudeTranscript(p carryPace, path string) (*os.File, os.FileInfo, error) {
	return fsprobe.OpenRegularPaced(path, func(op string) { p.at(op, path) }, p.stat)
}

// claudeTranscriptExtends reports whether the transcript longer begins with
// every byte of shorter. Only two opened regular files answer the question:
// an open refused on either — absent, a link, not a plain file — is a look
// that did not happen, never evidence the copies diverge (#7539). The
// comparison runs in a paced flight whose bound is per read (#7383), and err
// is a lookup in it that did not answer, or failed: then af could not tell.
// Each transcript is opened the way openCarryFileAt opens a carried copy:
// non-blocking and no-follow, with a regular-file refusal on the opened
// descriptor, so a FIFO or symlink planted at a transcript path between the
// listing's lstat and this open is answered within the bound rather than
// wedging the flight (the one bounded open #7389 wrapped without the guard
// its siblings carry).
func claudeTranscriptExtends(longer, shorter claudeTranscript) (bool, error) {
	longPath, shortPath := filepath.Join(longer.dir, longer.name), filepath.Join(shorter.dir, shorter.name)
	return fsprobe.Paced("Claude transcript comparison", longPath+"\x00"+shortPath,
		func(step func(), stat fsprobe.RegularStatFunc) (bool, error) {
			p := pacedCarryWalk(step, stat)
			long, longInfo, err := openClaudeTranscript(p, longPath)
			if err != nil {
				return false, err
			}
			defer long.Close()
			short, shortInfo, err := openClaudeTranscript(p, shortPath)
			if err != nil {
				return false, err
			}
			defer short.Close()
			if longInfo.Size() < shortInfo.Size() {
				return false, nil
			}
			if os.SameFile(longInfo, shortInfo) {
				return true, nil
			}
			same, err := carryPrefixMatches(p, long, short, shortInfo.Size())
			if err != nil {
				return false, err
			}
			return same, nil
		})
}

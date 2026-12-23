package session

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/quota"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// This file is the structural half of #6944: when Claude's usage-limit banner
// wraps in a narrow pane, the pane-derived reset can pick the wrong timezone —
// or no timezone at all — and the session parks to auto-resume at the wrong
// instant. Claude's own transcript settles it without any pane text: a refused
// request is recorded with apiError="usage_limit_reached" and the wall's reset
// instant in epoch seconds. The pane stays the detection trigger; this method
// is the authoritative reset source whenever the transcript carries the
// refusal record, and scoping is what keeps it honest:
//
//   - ClaudeRunTranscriptDirs already answers for the session's CURRENT
//     account (agentaccount.Selected) and launch directory, so a transcript
//     from an account the session swapped away from — or a different
//     worktree's project — is never a candidate (Captain's #6944 adjustment).
//   - Usage limits are per-account, so the freshest refusal record across
//     the candidate transcripts IS the wall's freshest statement; ordering
//     is by the record's own timestamp, which file position cannot supply.
//   - A malformed claim (the record's shape but unreadable fields) supplies
//     nothing — "unknown" — rather than a guessed instant, and a stale or
//     reset-less freshest claim supplies nothing rather than resurrecting an
//     older wall.
//   - Directory scoping cannot attribute records inside a CARRIED file: an
//     account swap copies the conversation transcript wholesale into the new
//     account's home, so the first carried-prefix bytes are the swapped-away
//     account's records. The durable watermark the carry writes
//     (handoff.State.CarriedPrefixes, merged with the unrecorded-carry
//     quarantine) bounds each file's eligible region — a claim below it is
//     the source account's wall and is skipped (#6944 review). And when the
//     carry quarantine overflows into an account-level flag
//     (handoff.Rails.QuarantinedAccounts), no record under that home can
//     prove a reset at all (#6975 review).
//
// Cost: the poll consults this on every unchanged-pane tick while a banner
// shows, and the sweep is serial — so per-file claims are memoized on the
// instance by file fingerprint (mtime+size), and only a transcript that
// actually grew or changed is re-read (#6975 review).

// claudeLimitTailBytes bounds the scan to the transcript's tail: a refusal
// record current enough to describe the pane's live wall was appended
// recently, and transcripts grow unboundedly otherwise. Generous against
// multi-KB records so a refusal a few records back still lands inside.
const claudeLimitTailBytes = 512 * 1024

// ClaudeActiveLimitReset returns the reset instant the session's Claude
// transcripts prove for the wall the pane is showing, or ok=false when they
// prove none — no refusal record, the freshest claim expired or malformed or
// reset-less, a non-claude session, or no transcript access at all. now is
// the caller's clock: a refusal whose resetsAt already passed is a wall that
// ended, not a wall (the same compare Claude itself applies before treating
// a recorded limit as current).
//
// banner is the sighting's matched banner text (LimitSighting.BannerText) —
// it names WHICH wall the pane shows. The reset must come from the refusal
// the pane shows (#6975 review): when the session's conversation id is known
// that narrows candidates to the session's own transcript file; otherwise
// only a record whose display text carries the same banner can be the wall
// (a sibling conversation's refusal for a DIFFERENT limit — a five_hour
// record overriding a weekly wall — is never this wall's). When nothing
// proves the candidate is the one on screen the pane parse stands instead.
func (i *Instance) ClaudeActiveLimitReset(now time.Time, banner string) (time.Time, bool) {
	claim, ok := i.claudeLimitClaimForBanner(now, banner, false)
	if !ok || claim.verdict != quota.ClaudeLimitParsed || claim.record.ResetsAt == nil {
		return time.Time{}, false
	}
	if !claim.record.ResetsAt.After(now) {
		// The record's deadline is spent. When it is ALSO the deadline this
		// row already recorded from it, the consult keeps answering it —
		// the same-wall dedupe then leaves the stored instant alone instead
		// of the pane's reset-less re-sight erasing it one tick before the
		// auto-resume scheduler's grace can consume it (#6975 review). A
		// spent record the row does not carry proves nothing: it may be an
		// older wall's residue.
		if stored, ok := i.LimitResetAt(); ok && stored.Equal(*claim.record.ResetsAt) {
			return *claim.record.ResetsAt, true
		}
		return time.Time{}, false
	}
	return *claim.record.ResetsAt, true
}

// claudeLimitClaimForBanner is the freshest refusal claim in the session's
// Claude transcripts that can be the wall the pane shows: the session's own
// conversation file when its id is known, else a record whose display text
// carries the banner. ok=false when nothing can prove a candidate is that
// wall — no transcript access, or neither a conversation id nor banner text.
//
// ownOnly restricts the answer to the session's own conversation file and
// refuses outright when its id is unknown. A banner-text match across the
// launch project can establish the account's reset — every conversation on
// one account shares the wall — but not that THIS session's prompt was the
// one refused: a sibling session in the same repo writes to the same
// project directory (#8473 review).
func (i *Instance) claudeLimitClaimForBanner(now time.Time, banner string, ownOnly bool) (claudeLimitClaim, bool) {
	configDir, dirs, err := i.ClaudeRunTranscriptDirs()
	if err != nil {
		return claudeLimitClaim{}, false
	}
	convID := ""
	if conv := i.AgentConversation(); conv.Agent == tmux.ProgramClaude && conv.ID != "" &&
		claudeConversationFileRE.MatchString(conv.ID+".jsonl") {
		// The conversation id IS the transcript's file name — and the regex
		// confines it to uuid characters, so it can never escape the dir.
		convID = conv.ID
	}
	if ownOnly && convID == "" {
		return claudeLimitClaim{}, false
	}
	banner = claudeLimitNormText(banner)
	if convID == "" && banner == "" {
		// No conversation identity and no banner text: nothing can prove a
		// candidate is the wall on screen — the pane parse stands.
		return claudeLimitClaim{}, false
	}
	return i.newestClaudeLimitClaim(configDir, dirs, convID, banner, now)
}

// claudeLimitClaim is one transcript's freshest usage-limit statement.
type claudeLimitClaim struct {
	verdict quota.ClaudeLimitVerdict
	record  quota.ClaudeLimitRecord
	// sortAt orders claims across files and inside one file: the record's
	// own timestamp for parsed claims, its extracted timestamp (or the
	// file's mtime) for malformed ones — a malformed record can still carry
	// a valid ordering key, and an old malformed claim must not shadow the
	// newer claims its file keeps accruing.
	sortAt time.Time
}

// claudeLimitScanEntry is the memoized claims for one transcript at one file
// fingerprint — the decode result for exactly the bytes (modTime, size)
// describes, read under exactly that carried-prefix watermark. A file that
// grew or changed since the memo re-scans; an unchanged file replays its
// claims without re-decoding its tail. The watermark is part of the key
// because an account carry changes which bytes the scan may trust WITHOUT
// touching the file — a carry landing between polls must re-scan (#6944
// review). Every refusal claim in the eligible region is kept, not just the
// freshest: the caller's filters (a future record timestamp, a banner the
// text must match) change per tick, so they apply at selection time rather
// than being baked into the memo.
type claudeLimitScanEntry struct {
	modTime   time.Time
	size      int64
	watermark int64
	claims    []claudeLimitClaim
	// turns are the timestamps of the successful assistant turns in the
	// same eligible region (quota.ParseClaudeTurnLine) — the evidence that
	// a wall ended before the date its banner names (#8634).
	turns []time.Time
}

// claudeLimitSnapshot reads the durable carry bookkeeping: the first
// watermark bytes of a carried transcript are the SOURCE account's records,
// not the current account's — an account swap carries the conversation file
// wholesale, so directory scoping alone cannot attribute the records (#6944
// review). A missing store is an empty snapshot; a corrupt one fails
// closed — the scan cannot prove record provenance, so every file reads as
// fully carried rather than one carried byte leaking through.
func claudeLimitSnapshot() (handoff.Snapshot, error) {
	store, err := handoff.DefaultStore()
	if err != nil {
		return handoff.Snapshot{}, err
	}
	railsStore, err := handoff.DefaultRailsStore()
	if err != nil {
		return handoff.Snapshot{}, err
	}
	snap, stateErr, railsErr := handoff.LoadSnapshot(store, railsStore)
	if stateErr != nil {
		return handoff.Snapshot{}, stateErr
	}
	if railsErr != nil {
		return handoff.Snapshot{}, railsErr
	}
	return snap, nil
}

// newestClaudeLimitClaim returns the freshest refusal claim across the
// candidate transcript directories, memoizing each file's claims by
// fingerprint so an unchanged pane tick does not re-read every tail.
// configDir is the selected account's home — the key QuarantinedAccounts
// carries: an account whose carry quarantine overflowed cannot name which
// of its transcripts is poison, so NO record under it may prove a reset —
// the same fail-closed rule internal/quotaobs applies (#6975 review).
//
// convID, when known, narrows candidates to the session's own transcript
// file — sibling conversations' refusals may be a different limit's wall
// and are never this one's (#6975 review). When it is empty, only a record
// whose display text carries banner (the pane's matched banner lead) can be
// the wall on screen; a MALFORMED claim carries no readable text, so it is
// never banner-gated — it keeps its "unproven freshest statement" shadow:
// it supplies nothing itself, but outranks a matching older claim rather
// than letting it stand. A record stamped in the future cannot describe the
// live wall and is skipped outright.
//
// File ownership is NOT wall identity either: the own file's freshest claim
// can be an EARLIER wall's refusal — a still-future five-hour record left
// behind when the conversation rolled into a weekly wall whose own record
// is not yet readable (#6975 review). On either path a parsed claim whose
// named limit (its rateLimitType, else its text) contradicts the displayed
// banner's is skipped; an unnamed side cannot contradict.
func (i *Instance) newestClaudeLimitClaim(configDir string, dirs []string, convID, banner string, now time.Time) (claudeLimitClaim, bool) {
	bannerKind := ClaudeLimitKindOf(banner)
	snap, snapErr := claudeLimitSnapshot()
	if snapErr == nil && configDir != "" && snap.AccountUntrusted(configDir) {
		return claudeLimitClaim{}, false
	}
	var prefixes map[string]int64
	if snapErr == nil {
		prefixes = snap.EffectiveCarriedPrefixes()
	}
	// A carry that predates Claude watermarks left no durable boundary at
	// all — but the session row durably marks the conversation it carries
	// (ConversationCaptureCarried). Its transcript file cannot attribute
	// ANY record to either account: below the unknown boundary is the
	// source's refusal, above it the target's appends — with no mark the
	// two are indistinguishable, so the whole file reads as carried.
	carriedName := ""
	if conv := i.AgentConversation(); conv.CaptureKind == ConversationCaptureCarried && conv.ID != "" {
		carriedName = conv.ID + ".jsonl"
	}
	own := ""
	if convID != "" {
		own = convID + ".jsonl"
	}
	i.claudeLimitScanMu.Lock()
	defer i.claudeLimitScanMu.Unlock()
	cache := i.claudeLimitScan
	if cache == nil {
		cache = make(map[string]claudeLimitScanEntry)
	}
	live := make(map[string]claudeLimitScanEntry, len(cache))
	var best claudeLimitClaim
	found := false
	// On the unknown-id path each file is a different conversation, and the
	// generic lead ("Claude usage limit reached.") cannot tell which one's
	// wall the pane shows: two files whose freshest eligible claims name
	// DIFFERENT limits are a provable ambiguity — fall back to the pane
	// rather than answer for the wrong wall (#6975 review).
	namedKinds := map[string]struct{}{}
	for _, dir := range dirs {
		transcripts, err := claudeProjectTranscripts(dir)
		if err != nil {
			continue
		}
		for _, transcript := range transcripts {
			if own != "" && transcript.name != own {
				// The known conversation names its file — siblings are out
				// of scope; their refusals may be a different limit's wall.
				continue
			}
			path := filepath.Join(dir, transcript.name)
			entry, ok := cache[path]
			info, err := os.Stat(path)
			if err != nil {
				continue
			}
			// A failed watermark load reads as "everything is carried
			// poison": the file may still hold the source account's
			// refusal, so no byte in it can prove a reset.
			// A carried conversation af holds no record for falls back to
			// the whole file; a recorded zero is a record — that carry
			// copied nothing, so every byte is this account's (#7270).
			watermark := int64(math.MaxInt64)
			if snapErr == nil {
				var recorded bool
				watermark, recorded = prefixes[filepath.Clean(path)]
				if !recorded && carriedName != "" && filepath.Base(path) == carriedName {
					watermark = math.MaxInt64
				}
			}
			if !ok || !entry.modTime.Equal(info.ModTime()) || entry.size != info.Size() ||
				entry.watermark != watermark {
				claims, turns, err := transcriptLimitClaims(path, info.ModTime(), watermark)
				if err != nil {
					continue
				}
				entry = claudeLimitScanEntry{
					modTime: info.ModTime(), size: info.Size(), watermark: watermark, claims: claims, turns: turns,
				}
			}
			live[path] = entry
			// Claims within one file are one conversation's sequential
			// walls — the freshest eligible speaks for it; its kind counts
			// toward the cross-file ambiguity check.
			var fileBest claudeLimitClaim
			fileFound := false
			for _, claim := range entry.claims {
				if claim.sortAt.After(now) {
					// A record stamped in the future cannot describe the
					// live wall — its claimed timestamp is not evidence
					// (#6975 review).
					continue
				}
				if claim.verdict == quota.ClaudeLimitParsed && bannerKind != "" {
					if kind := claudeLimitRecordKind(claim.record); kind != "" && kind != bannerKind {
						// The record provably names a different limit
						// than the wall on screen — its refusal belongs
						// to a wall this conversation already passed
						// (#6975 review).
						continue
					}
				}
				if own == "" && claim.verdict == quota.ClaudeLimitParsed &&
					!claudeLimitTextMatches(claim.record.Text, banner) {
					continue
				}
				if !fileFound || claim.sortAt.After(fileBest.sortAt) {
					fileBest, fileFound = claim, true
				}
			}
			if !fileFound {
				continue
			}
			if fileBest.verdict == quota.ClaudeLimitParsed {
				if kind := claudeLimitRecordKind(fileBest.record); kind != "" {
					namedKinds[kind] = struct{}{}
				}
			}
			if !found || fileBest.sortAt.After(best.sortAt) {
				best, found = fileBest, true
			}
		}
	}
	i.claudeLimitScan = live
	if found && own == "" && len(namedKinds) > 1 {
		return claudeLimitClaim{}, false
	}
	return best, found
}

// transcriptLimitClaims reads the transcript's tail and returns EVERY
// refusal claim it holds — the caller filters per tick (future stamps,
// banner matching), so the memoized decode stays valid across filter
// changes. mtime is the ordering fallback for a malformed claim whose own
// timestamp is unreadable. The eligible region is [watermark, size): bytes
// below the carried-prefix watermark are the SOURCE account's records — a
// refusal recorded before the file carried cannot supply the new account's
// reset. turns are the region's successful assistant turns, by timestamp: the
// same watermark bounds them, so a turn the source account served before the
// carry cannot prove the new account's wall ended (#8634).
func transcriptLimitClaims(path string, mtime time.Time, watermark int64) ([]claudeLimitClaim, []time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	offset := int64(0)
	if size := info.Size(); size > claudeLimitTailBytes {
		offset = size - claudeLimitTailBytes
	}
	if watermark > offset {
		offset = watermark
	}
	if offset >= info.Size() {
		return nil, nil, nil
	}
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return nil, nil, err
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	lines := bytes.Split(tail, []byte{'\n'})
	if offset > 0 && offset != watermark {
		// A window opening mid-file begins inside a line — the first
		// fragment is not a record start and is dropped. Opening exactly
		// AT the watermark is different: the watermark is a record
		// boundary by contract, so the first line IS a complete record
		// and stays — the same rule internal/rateindex applies.
		lines = lines[1:]
	}
	var claims []claudeLimitClaim
	var turns []time.Time
	for _, raw := range lines {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		verdict, record := quota.ParseClaudeLimitRecordLine(line)
		var sortAt time.Time
		switch verdict {
		case quota.ClaudeLimitParsed:
			sortAt = record.RecordedAt
		case quota.ClaudeLimitMalformed:
			var ok bool
			if sortAt, ok = claudeClaimTimestamp(line); !ok {
				sortAt = mtime
			}
		default:
			if at, ok := quota.ParseClaudeTurnLine(line); ok {
				turns = append(turns, at)
			}
			continue
		}
		claims = append(claims, claudeLimitClaim{verdict: verdict, record: record, sortAt: sortAt})
	}
	return claims, turns, nil
}

// claudeLimitNormText normalizes banner/record text for comparison: fold
// the typographic apostrophe Claude's renderer emits ("’") to ASCII and
// collapse all whitespace — a wrapped pane can break the matched banner
// anywhere, and the record's display text carries its own spacing.
func claudeLimitNormText(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "’", "'")), " ")
}

// claudeLimitTextMatches reports whether the record's display text carries
// the pane's banner lead — the proof that the record is the refusal the
// pane shows rather than a sibling conversation's wall for a different
// limit (#6975 review).
func claudeLimitTextMatches(recordText, banner string) bool {
	return strings.Contains(claudeLimitNormText(recordText), banner)
}

// ClaudeLimitKindOf names the limit a text advertises — Claude's display
// language ("5-hour limit", "session limit", "Opus limit", "weekly limit")
// and its structural rateLimitType spellings share the same vocabulary here so
// either side of a contradiction check can come from either carrier. The
// model-specific kinds check first: a "seven_day_opus" type or an "Opus
// weekly" banner is the opus pool, not the plain weekly one. "" means the
// text names no limit kind af recognizes: it cannot contradict anything.
// task's claudeTimeOnlyWindow keys the time-only reset window on it (#8634).
func ClaudeLimitKindOf(text string) string {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "opus"):
		return "opus"
	case strings.Contains(lower, "sonnet"):
		return "sonnet"
	case strings.Contains(lower, "5-hour"), strings.Contains(lower, "5 hour"),
		strings.Contains(lower, "5_hour"), strings.Contains(lower, "five-hour"),
		strings.Contains(lower, "five hour"), strings.Contains(lower, "five_hour"),
		strings.Contains(lower, "session limit"):
		return "five_hour"
	case strings.Contains(lower, "week"), strings.Contains(lower, "7-day"),
		strings.Contains(lower, "7 day"), strings.Contains(lower, "7_day"),
		strings.Contains(lower, "seven-day"), strings.Contains(lower, "seven day"),
		strings.Contains(lower, "seven_day"):
		return "seven_day"
	}
	return ""
}

// claudeLimitRecordKind is the limit kind a refusal record names: its
// structural rateLimitType when af recognizes it, else its display text's —
// the refusal record and the pane banner render the same wall's language
// (#6975 review).
func claudeLimitRecordKind(record quota.ClaudeLimitRecord) string {
	if kind := ClaudeLimitKindOf(record.RateLimitType); kind != "" {
		return kind
	}
	return ClaudeLimitKindOf(record.Text)
}

// claudeClaimTimestamp extracts a transcript line's own timestamp to order a
// malformed claim — the refusal shape may be wrong while the record's
// timestamp still sorts.
func claudeClaimTimestamp(line []byte) (time.Time, bool) {
	var rec struct {
		Timestamp string `json:"timestamp"`
	}
	if err := json.Unmarshal(line, &rec); err != nil {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, rec.Timestamp)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

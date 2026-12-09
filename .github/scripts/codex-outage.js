// Master Health Watch owns this one comment on the policy issue. The gate only
// reads it; availability here never substitutes for its per-head evidence.
const POLICY_ISSUE = 3932;
const MARKER = '<!-- codex-reviewer-outage:v1 ';
// Bootstrap includes the evidence window on #3932. History settles once it is
// older than the 24h recompute window below a complete sweep — the sweep's
// checkpoint (#8138) — and the window above it is rebuilt every run, so
// classifier fixes and late evidence still reach recent episodes without the
// rolling scan duplicating older outages or re-reading settled history.
const SCAN_SINCE = '2026-09-05T00:00:00.000Z';
const RECOMPUTE_WINDOW_MS = 24 * 60 * 60 * 1000;
const time = (value) => Date.parse(value || '');
const causeLabel = kind => ({
  failure: 'transient failure',
  'usage-limit': 'usage limit',
  unrecognised: 'unrecognised response',
})[kind] || 'unknown cause';
const hours = (start, end) => (Math.max(0, time(end) - time(start)) / 3600000).toFixed(1);

// Every foldable event one scanned PR yields: a Codex artifact classified as
// a real verdict (recovery evidence) or a reviewer-unavailable notice. Events
// before `since` are dropped; later ones are kept even past the run's clock —
// an artifact that lands between the sweep reading `now` and reading its PR
// must reach a later fold through the checkpoint pool rather than vanish
// behind a matching stamp (#8138 review). Every fold filters on `now` itself.
function pullEvents(pull, since) {
  const evidence = require('./auto-gate.js').codexEvidence;
  const events = [];
  for (const artifact of pull.artifacts) {
    if (artifact.user?.login !== evidence.CODEX_REVIEWER) continue;
    const body = artifact.body || '';
    const verdict = evidence.parseReviewedCommit(body);
    const unavailable = evidence.classifyCodexUnavailableArtifact(artifact);
    // A completion claim needs a real artifact, including for superseded commits.
    const responses = evidence.corroboratedCodexSummaryRows(artifact, pull.artifacts,
      (commit, at) => summaryCommitSince(pull, commit, at)).map(row => ({
      time: new Date(row.time).toISOString(), verdict: true,
    }));
    if (verdict || unavailable) responses.push({
      time: (verdict && artifact.updated_at) || artifact.submitted_at || artifact.created_at,
      verdict, kind: unavailable?.kind,
    });
    const eventBody = unavailable?.kind === 'unrecognised' ? unavailable.cause : body;
    for (const response of responses) {
      const at = time(response.time);
      if (!Number.isFinite(at) || at < time(since)) continue;
      events.push({ ...response, url: artifact.html_url, body: eventBody });
    }
  }
  return events;
}

// Verdict wins a timestamp tie. A real verdict is recovery even if it reports
// findings; recovery means review capacity returned, not that the code is clean.
// The url breaks any remaining tie, so the fold does not depend on the order
// its events were collected in — a fresh scan and a checkpoint resume read the
// same stream (#8138).
const eventOrder = (a, b) =>
  time(a.time) - time(b.time) ||
  Number(!!a.verdict) - Number(!!b.verdict) ||
  Number(a.kind === 'unrecognised') - Number(b.kind === 'unrecognised') ||
  Number(String(a.url) > String(b.url)) - Number(String(a.url) < String(b.url));

// The fold. `state` is { episodes, active }: the episodes so far and the one
// still open, if any. That pair is all the fold carries from one event to the
// next, which is what lets the sweep checkpoint it and resume later (#8138).
function foldEvents(state, events) {
  for (const event of events) {
    if (event.verdict) {
      if (state.active) {
        state.active.end = event.time;
        state.active.recovery = event.url;
        state.active = null;
      }
      continue;
    }
    // An unrecognised Codex response strongly says that no review happened,
    // but by itself is weak evidence of a repository-wide outage. It extends
    // an episode opened by a known limit/failure and never opens one alone.
    if (!state.active && event.kind === 'unrecognised') continue;
    if (!state.active) {
      state.active = { start: event.time, end: null, latest: null, merged: [], causes: [] };
      state.episodes.push(state.active);
    }
    state.active.causes ||= [];
    if (!state.active.causes.includes(event.kind)) state.active.causes.push(event.kind);
    state.active.latest = { time: event.time, url: event.url, body: event.body, kind: event.kind };
  }
  return state;
}

// A deep-enough copy that a fold can mutate. Keys a stored episode lacks stay
// absent: early #3932 episodes predate `causes`, and re-rendering them must
// not grow fields they were never written with.
function cloneEpisode(episode) {
  const copy = { ...episode, merged: [...(episode.merged || [])] };
  if (episode.causes) copy.causes = [...episode.causes];
  if (episode.latest) copy.latest = { ...episode.latest };
  return copy;
}

// The merge-attribution inputs for one PR: the qualifying notice times and
// whether a covering verdict beat the merge. Computed once, at read time,
// against the raw artifacts — the checkpoint pool persists them so a later
// fold re-places the count on its own boundaries without re-reading (#8138).
function mergeEvidence(pull) {
  const merged = time(pull.merged_at);
  if (!Number.isFinite(merged)) return null;
  const evidence = require('./auto-gate.js').codexEvidence;
  const artifacts = (pull.artifacts || []).filter(a => a.user?.login === evidence.CODEX_REVIEWER);
  const notices = artifacts.filter(a => evidence.isCodexUsageLimitArtifact(a))
    .map(a => a.created_at || a.submitted_at || a.updated_at)
    .filter(at => Number.isFinite(time(at)) && time(at) <= merged);
  // #3932's reconstruction: an observed limit before merge and no verdict
  // covering the merged head at that time. Late reviews cannot erase a merge.
  // "Covering" admits the same head names the gate accepted at merge time
  // (#4238): the sweep stores updateBranchContentHead's proof on
  // pull.contentHead, and evidenceHeadShasFor keeps this check and the gate's
  // on one equivalence (#4241) — a second copy would drift again.
  const covering = evidence.evidenceHeadShasFor(pull.head.sha, pull.contentHead);
  const covered = artifacts.some(a => covering.some(sha => {
    const verdict = evidence.parseVerdictArtifact(a, sha, artifacts, summaryCommitSince(pull, sha, merged));
    return verdict && verdict.time <= merged;
  }));
  return { merged_at: pull.merged_at, notices, covered };
}

// Attribute to the episode holding the latest qualifying notice. Recovery can
// precede the merge; notices after the merge cannot move it.
function attributeMerge(episodes, notices, merged, now) {
  let attributed;
  let latest = -Infinity;
  for (const episode of episodes) {
    const episodeEnd = time(episode.end || now);
    for (const at of notices) {
      const t = time(at);
      if (t >= time(episode.start) && t <= episodeEnd && t <= merged && t >= latest) {
        attributed = episode;
        latest = t;
      }
    }
  }
  return attributed;
}

// Re-place the degraded-merge count of every PR in `merges` ([number, inputs]
// pairs): its previous attribution is removed — including from frozen
// history — and its inputs land it on the boundaries the fold just drew. PRs
// not listed keep their recorded counts.
function attributeMerges(episodes, merges, now) {
  for (const [number, merge] of merges) {
    for (const episode of episodes) episode.merged = episode.merged.filter(n => n !== number);
    const merged = time(merge?.merged_at);
    if (!merge || merge.covered || !Number.isFinite(merged) || merged > time(now)) continue;
    const attributed = attributeMerge(episodes, merge.notices, merged, now);
    if (attributed) attributed.merged.push(number);
  }
  for (const episode of episodes) {
    episode.merged = [...new Set(episode.merged)].sort((a, b) => a - b);
  }
}

// A from-scratch fold of `pulls` over frozen history: frozen boundaries stay
// put but still take merge attribution.
function aggregate(pulls, now = new Date().toISOString(), since = SCAN_SINCE, frozen = []) {
  const events = pulls.flatMap(pull => pullEvents(pull, since))
    .filter(event => time(event.time) <= time(now)).sort(eventOrder);
  const state = foldEvents({ episodes: frozen.map(cloneEpisode), active: null }, events);
  attributeMerges(state.episodes, pulls.map(pull => [pull.number, mergeEvidence(pull)]), now);
  return state.episodes;
}

// Reconstruct the anchor as of the row/merge, so a later rewind cannot erase
// a genuine historical recovery. Unknown dates from the live sweep abort it.
function summaryCommitSince(pull, commit, at) {
  const dates = Object.entries(pull.commitDates || {}).filter(([sha]) => sha.startsWith(commit));
  const pushes = (pull.headForcePushes || []).filter(push =>
    push.afterCommit?.oid?.startsWith(commit) && time(push.createdAt) <= at);
  const markers = pull.artifacts.filter(a => a.user?.login === 'sachiniyer' &&
    time(a.created_at) <= at &&
    new RegExp(`^Head SHA: ${commit}[0-9a-f]*\\s*$`, 'm').test(a.body || ''));
  return Math.max(time(pull.created_at) || 0, ...dates.map(([, date]) => time(date) || 0),
    ...pushes.map(push => time(push.createdAt)), ...markers.map(a => time(a.created_at) || 0));
}

async function readForcePushes(api, repo, number) {
  const [owner, name] = repo.split('/');
  const pushes = [];
  let cursor;
  do {
    const response = await api('graphql', { query: `query($owner: String!, $name: String!, $number: Int!, $cursor: String) {
      repository(owner: $owner, name: $name) { pullRequest(number: $number) {
        timelineItems(first: 100, after: $cursor, itemTypes: [HEAD_REF_FORCE_PUSHED_EVENT]) {
          pageInfo { hasNextPage endCursor }
          nodes { ... on HeadRefForcePushedEvent { createdAt afterCommit { oid } } }
        }
      } }
    }`, variables: { owner, name, number, ...(cursor ? { cursor } : {}) } });
    const timeline = response.data?.repository?.pullRequest?.timelineItems;
    if (!timeline || response.errors) throw new Error(`Unreadable force-push history: PR #${number}`);
    pushes.push(...timeline.nodes);
    cursor = timeline.pageInfo.hasNextPage ? timeline.pageInfo.endCursor : null;
    if (timeline.pageInfo.hasNextPage && !cursor) throw new Error('Missing force-push cursor');
  } while (cursor);
  if (pushes.some(push => !Number.isFinite(time(push.createdAt)))) throw new Error('Unreadable force-push date');
  return pushes;
}

// The content-head proof the gate runs at merge time (#3803, #4238), resolved
// for the head a merged PR carried. The sweep's `api` is a `gh api` route
// helper, so an octokit-shaped adapter answers the three reads the proof makes
// — commit, compare, recursive tree. A read that cannot be answered throws out
// of retryRead and aborts the sweep rather than silently narrowing the
// covering-head set to the merged head alone (#4241).
//
// One narrow exception (#5776): a stacked PR records a sibling head branch as
// its base, and auto-merge deletes that branch when the stack collapses. The
// gate's proof compares against the base BRANCH, which no longer exists, so
// the proof cannot be run at all. A recorded base SHA cannot stand in for it —
// the proof needs the base TIP the update-branch merge was cut from, and the
// recorded SHA is the base as of the last PR update. So that PR is classified
// as unprovable (no content head; its covering set is the merged head alone,
// the same answer as a merge the proof rejects) and the reason is logged. It
// applies only when the compare answers 404 AND a second read confirms the
// base ref is gone; any other failure (5xx, rate limit, auth, a 404 with the
// ref still present) still throws and aborts the sweep, as #4629 designed.
class BaseRefDeleted extends Error {}

async function baseRefIsGone(api, root, baseRefName) {
  try {
    await api(`${root}/git/ref/heads/${baseRefName}`, { singlePage: true });
    return false;
  } catch (error) {
    if (ghHttpStatus(error) === 404) return true;
    throw error;
  }
}

async function readUpdateBranchContentHead(api, root, pull, log = console.error) {
  const headSha = pull.head?.sha;
  const baseRefName = pull.base?.ref;
  if (!headSha || !baseRefName) return null;
  const head = await api(`${root}/commits/${headSha}`, { singlePage: true });
  if (!Array.isArray(head?.parents)) throw new Error(`Unreadable head commit: ${headSha}`);
  const single = async (route) => ({ data: await api(`${root}/${route}`, { singlePage: true }) });
  const github = {
    rest: {
      repos: {
        getCommit: ({ ref }) => single(`commits/${ref}`),
        compareCommitsWithBasehead: async ({ basehead, per_page }) => {
          try {
            return await single(`compare/${basehead}?per_page=${per_page || 100}`);
          } catch (error) {
            if (ghHttpStatus(error) === 404 && await baseRefIsGone(api, root, baseRefName)) {
              throw new BaseRefDeleted(`base branch ${baseRefName} no longer exists`);
            }
            throw error;
          }
        },
      },
      git: {
        getTree: ({ tree_sha, recursive }) =>
          single(`git/trees/${tree_sha}${recursive ? '?recursive=1' : ''}`),
      },
    },
  };
  const [owner, name] = root.split('/');
  try {
    return await require('./auto-gate.js').codexEvidence.updateBranchContentHead({
      github,
      context: { repo: { owner, repo: name } },
      baseRefName,
      headSha,
      headParents: head.parents.map(parent => ({ oid: parent.sha })),
    });
  } catch (error) {
    if (!(error instanceof BaseRefDeleted)) throw error;
    log(`codex-outage: PR #${pull.number} content head unprovable — ${error.message}; counting its merged head only (#5776)`);
    return null;
  }
}

// An incomplete sweep carries the last complete episodes verbatim and says so:
// `observedAt` stays at the previous complete scan so gateNotice's "as of"
// keeps describing the data's real age, and the record marks itself partial
// rather than posing as a clean read (#4629).
function render(episodes, now, incomplete = null, scan = null) {
  const active = episodes.at(-1);
  const heading = incomplete
    ? 'Codex reviewer availability — unknown (sweep incomplete)'
    : active && !active.end
      ? `Codex reviewer unavailable since ${active.start}`
      : 'Codex reviewer availability — recovered';
  const lines = [`## ${heading}`, '', 'Owned by Master Health Watch. Policy and evidence: #3932.',
    `Last sweep: ${now}. History scanned since ${SCAN_SINCE}.`,
    'Degraded merges are reconstructed from pre-merge reviewer-unavailable notices and absence of a verdict covering the merged head — where coverage admits the content head the gate\'s update-branch proof verifies, the same head set the gate accepts (the #3932 method, #4238\'s equivalence).', ''];
  if (incomplete) {
    lines.push(`**This sweep was incomplete** — ${escapeCommentDelimiters(incomplete.reason)}. ` +
      `${incomplete.quotaResetAt ? `The ${escapeCommentDelimiters(incomplete.quotaResetPool || 'core')} quota resets at ${escapeCommentDelimiters(incomplete.quotaResetAt)}. ` : ''}` +
      `The episode history below is the last complete record${incomplete.observedAt ? `, observed ${incomplete.observedAt}` : ''}; nothing in it reflects this run.`, '');
  }
  // An open episode's elapsed time stops at the last complete observation —
  // a recovery may have happened in the unobserved gap, so `now` would claim
  // an unbroken outage the failed sweep never saw.
  const horizon = incomplete?.observedAt || now;
  for (const episode of [...episodes].reverse()) {
    lines.push(`### Unavailable since ${episode.start}`, `${hours(episode.start, episode.end || horizon)}h elapsed.`,
      `Observed causes: ${(episode.causes || []).map(causeLabel).join(', ') || 'not recorded'}.`,
      `Latest reviewer-unavailable notice: [${episode.latest.time}](${episode.latest.url})`,
      // A pooled notice whose artifact had an empty body is stored without
      // one (#8138); its kind stands in for the quote.
      `> ${escapeCommentDelimiters(episode.latest.body || `(${causeLabel(episode.latest.kind)})`).replace(/\n/g, '\n> ')}`,
      `Degraded merges: ${episode.merged.length}${episode.merged.length ? ` (${episode.merged.map(n => `#${n}`).join(', ')})` : ''}.`,
      episode.end ? `Recovered: ${episode.end} — [first real verdict](${episode.recovery}). Final degraded-merge count: ${episode.merged.length}.`
        : incomplete ? `Status: unavailable as of ${horizon} (last complete observation).`
          : 'Status: unavailable.', '');
  }
  const json = JSON.stringify({
    episodes,
    observedAt: incomplete?.observedAt || now,
    // The checkpoint and its pool (#8138) — present on complete and
    // incomplete records alike, and absent in records written before it
    // existed, which readRecord still parses fine.
    ...(scan ? { scan } : {}),
    ...(incomplete ? { incomplete: {
      at: incomplete.at, reason: incomplete.reason,
      // The reset instant travels in its own field: the reason above is the
      // error message sliced to fit, and gh's real shape already fills it
      // (#7967 R2), so the reset can never be truncated away here. The pool
      // travels with it — the give-up text above names it (W3).
      ...(incomplete.quotaResetAt ? { quotaResetAt: incomplete.quotaResetAt,
        quotaResetPool: incomplete.quotaResetPool || 'core' } : {}),
    } } : {}),
  }).replace(/--/g, '-\\u002d');
  lines.push(`${MARKER}${json} -->`);
  return lines.join('\n');
}

function escapeCommentDelimiters(value) {
  return String(value || '').replace(/--/g, '-\\u002d');
}

function readRecord(comment) {
  if (comment.user?.login !== 'sachiniyer') return null;
  const body = comment.body || '';
  const index = body.lastIndexOf(MARKER);
  if (index < 0) return null;
  try {
    const state = JSON.parse(body.slice(index + MARKER.length, body.indexOf(' -->', index)));
    return Array.isArray(state.episodes) ? state : null;
  } catch { return null; }
}

async function gateNotice({ github, context, since, kind = "usage-limit", now = new Date().toISOString() }) {
  let suffix = ' (repository record not yet updated; duration observed on this PR)';
  let start = since;
  let description = kind === 'failure'
    ? 'unavailable after a transient failure'
    : kind === 'unrecognised'
      ? 'unavailable after an unrecognised response'
      : 'usage-limited';
  let observedCauses = '';
  try {
    const comments = await github.paginate(github.rest.issues.listComments, {
      ...context.repo, issue_number: POLICY_ISSUE, per_page: 100,
    });
    const record = comments.map(comment => ({ comment, state: readRecord(comment) })).find(r => r.state);
    const state = record?.state;
    // An incomplete record's episodes are the last complete scan, verbatim;
    // adopting a stale active episode would claim an outage across a window
    // the failed sweep never observed (#4629). The PR's own evidence keeps
    // the duration local instead.
    const active = state && !state.incomplete ? state.episodes.at(-1) : null;
    if (state?.incomplete) {
      suffix = ` (Master Health Watch sweep incomplete at ${state.incomplete.at || state.observedAt}; duration observed on this PR)`;
    }
    if (active && !active.end && time(active.start) <= time(since)) {
      start = active.start;
      const causes = active.causes || [];
      if (causes.length !== 1 || causes[0] !== kind) {
        description = 'unavailable';
        observedCauses = ` (${causes.map(causeLabel).join(', then ') || 'causes not recorded'})`;
      }
      suffix = ` (Master Health Watch as of ${record.state.observedAt}; ${record.comment.html_url})`;
    }
  } catch {
    suffix = ' (repository record unavailable; duration observed on this PR)';
  }
  return `Codex ${description} since ${start}, ${hours(start, now)}h ago${observedCauses}${suffix}`;
}

// api paginates GET collections; the caller wraps `gh api`, so this scheduled
// task adds no dependency or gate polling.
// A scan read that outlives api's retries must not pass for a clean sweep —
// and must not exit without writing (#4629): the run stops scanning (a dead
// window outlasted its backoff), preserves the last complete episodes, and
// the record written below marks itself incomplete. Only the two irreducible
// calls stay fatal: the record read (an unreadable record cannot be PATCHed,
// and a blind POST could duplicate it) and the write itself.
// #8138: one run's scan cost is bounded. The checkpoint below means a run
// reads only PRs updated since the previous run plus whatever an earlier run
// left unread, but a fresh repo or a long outage of the sweep itself can still
// leave more than one quota hour's reads, so the scan stops after this many
// `gh` calls and the next hourly run resumes from the persisted checkpoint and
// pool. Against the shared 5000-per-hour core quota — which the gate, the
// merger and Master Health Watch draw on too — 500 leaves the other automation
// over 90% of the hour even in the worst run; the steady state, ~25 PRs a day
// at three to six calls each, uses a few dozen.
const SWEEP_SCAN_CALL_BUDGET = 500;
// The pool holds the recompute window's events beside the episode history
// the record already carries (#3932's was 124,311 characters on 2026-12-02);
// an ordinary day's window is ~8k. A pool past this narrows the window rather
// than shedding entries: a dropped stamp means a re-read, and a window too big
// for one run's budget would then re-read the same PRs forever. The window
// halves down to its floor, an hour, which stays below `now` so a read racing
// a just-created artifact cannot settle past an event it never saw.
const POOL_MAX_CHARS = 30000;
// The listing pages over sort=updated by offset, so it is not a snapshot: a PR
// updated while it runs jumps from a page not yet served to page 1, and the
// listing never sees it — a skip the checkpoint would then settle over for
// good (#8068's W6, made permanent). The jump pushes every PR between the two
// positions down one place, so the PR at the edge of the last page served is
// served again at the top of the next: a listing that serves no PR twice is a
// consistent snapshot. One that does is listed again, the PRs from every
// attempt kept, and a run whose listings all shifted reads its work but
// settles nothing and records itself incomplete — the next run lists afresh.
const LISTING_ATTEMPTS = 2;
const RECOMPUTE_WINDOWS_MS = [24, 12, 6, 3, 1].map(hours => hours * 60 * 60 * 1000);
// Bump when codexEvidence's classification changes: the pool stores folded
// events, not raw artifacts, so a new classifier cannot re-derive them — a
// version mismatch drops every stamp and its events, and the window after the
// checkpoint is read again. The checkpoint itself stands: like a frozen
// episode, history at or before it is settled. So do merge stubs' attribution
// inputs: a stub's PR can sit at or below the checkpoint, where no listing
// returns it, and its count has reached no rendered episode yet. A bump that
// changes the stub shape (m, n) itself must convert it here. v3: the
// checkpoint replaced v2's watermark.
const SCAN_POOL_VERSION = 3;

// The pool's wire shape: one entry per PR updated after the checkpoint —
// u = the updated_at it was read at, e = its events after the checkpoint
// (t time, u artifact url, v verdict flag, k unavailable kind, b notice body).
// A merged PR whose notices could degrade it also carries its attribution
// inputs — m = merged_at, n = qualifying notice times — so a later fold
// re-places the count without re-reading the PR. An entry without `u` is a
// stub: attribution inputs only, no read claimed, so its PR is read again.
const storeEvent = (event) => ({
  t: event.time, u: event.url,
  ...(event.verdict ? { v: 1 } : {}),
  ...(event.kind ? { k: event.kind } : {}),
  ...(event.body && !event.verdict ? { b: String(event.body) } : {}),
});
const loadEvent = ({ t, u, v, k, b }) => ({ time: t, url: u, verdict: !!v, kind: k, body: b });
const storeEntry = (entry) => ({
  ...(entry.u ? { u: entry.u, e: entry.events.map(storeEvent) } : {}),
  ...(entry.merge ? { m: entry.merge.merged_at, n: entry.merge.notices } : {}),
});
function loadPool(stored) {
  const pool = {};
  for (const [pr, entry] of Object.entries(stored || {})) {
    const number = Number(pr);
    if (!Number.isInteger(number) || !entry) continue;
    pool[number] = {
      u: entry.u,
      events: (entry.e || []).map(loadEvent),
      merge: entry.m ? { merged_at: entry.m, notices: entry.n || [], covered: false } : null,
    };
  }
  return pool;
}

const mergeStubs = (events) => Object.fromEntries(Object.entries(events || {})
  .filter(([, entry]) => entry?.m).map(([pr, entry]) => [pr, { m: entry.m, n: entry.n }]));

// Only a merge that can be degraded needs its inputs carried: with no
// qualifying notice, or with a covering verdict, it never counts.
function poolMerge(pull) {
  const merge = mergeEvidence(pull);
  return merge && merge.notices.length && !merge.covered ? merge : null;
}

// #8138: the sweep's durable state. Every event at or before `k` is already
// folded into the checkpoint: the episodes that ended by then (`finals`) and
// the one still open at `k`, as it stood at `k` (`at`). A run lists only PRs
// updated after `k` — a PR last updated at or before it holds no later event —
// and reads only those whose pooled stamp no longer matches, so it never
// re-scans settled history. The fold resumes from the checkpoint over the
// pooled and fresh events after `k`, so it sees exactly the stream a
// from-scratch fold would.
//
// A complete record's rendered episodes hold the finals (those ending at or
// before `k`). An incomplete record renders the last complete episodes
// verbatim (#4629), so when its checkpoint has moved past them it names the
// checkpoint they were folded to (`kc`) and carries the finals since then.
//
// A record without a checkpoint predates it. Its last complete fold covered
// every event up to `observedAt`, so the checkpoint sits the recompute window
// below that — lowered to just before any episode still open there, which is
// then rebuilt from live reads rather than trusted as of a cut it was never
// folded at — and never below the scan floor.
function loadCheckpoint(state, now) {
  const floor = time(SCAN_SINCE) - 1;
  const episodes = state?.episodes || [];
  const scan = state?.scan;
  if (scan && Number.isFinite(time(scan.k))) {
    const kc = Number.isFinite(time(scan.kc)) ? scan.kc : scan.k;
    return {
      k: scan.k,
      kc,
      finals: [...episodes.filter(episode => episode.end && time(episode.end) <= time(kc)),
        ...(scan.finals || [])].map(cloneEpisode),
      at: scan.at ? cloneEpisode(scan.at) : null,
      pool: loadPool(scan.v === SCAN_POOL_VERSION ? scan.events : mergeStubs(scan.events)),
    };
  }
  const observed = Math.min(time(state?.observedAt), time(now));
  let k = Number.isFinite(observed) ? observed - RECOMPUTE_WINDOW_MS : floor;
  const open = episodes.find(episode =>
    time(episode.start) <= k && (!episode.end || time(episode.end) > k));
  if (open) k = time(open.start) - 1;
  k = Math.max(k, floor);
  const iso = new Date(k).toISOString();
  return {
    k: iso,
    kc: iso,
    finals: episodes.filter(episode => episode.end && time(episode.end) <= k).map(cloneEpisode),
    at: null,
    pool: {},
  };
}

async function sweep(api, repo, now = new Date().toISOString(), { scanBudget = SWEEP_SCAN_CALL_BUDGET } = {}) {
  const root = `repos/${repo}`;
  const comments = await api(`${root}/issues/${POLICY_ISSUE}/comments?per_page=100`);
  const records = comments.filter(c => readRecord(c));
  if (records.length > 1) throw new Error('Multiple outage records; reconcile before updating');
  const previousState = records.length ? readRecord(records[0]) : null;
  const previous = previousState?.episodes || [];
  const checkpoint = loadCheckpoint(previousState, now);
  const { k, pool } = checkpoint;
  const since = new Date(time(k) + 1).toISOString();
  // The budget charges every `gh api` the scan makes — list pages, artifact
  // reads, commit reads, the graphql force-push timeline, the content-head
  // proof. Running out throws into the same incomplete-record path a dead
  // window takes (#8063), so the run degrades honestly instead of claiming a
  // clean read.
  // An api that counts its own requests (createGhApi) is charged those —
  // retries and extra pages included, so one call can overshoot the budget by
  // its own retries, never by another call. Any other api is charged per call.
  let scanCalls = 0;
  const requestsAtStart = api.requests;
  const spent = () => (Number.isFinite(requestsAtStart)
    ? Math.max(scanCalls, api.requests - requestsAtStart) : scanCalls);
  const budgetError = () => Object.assign(
    new Error(`scan stopped at the ${scanBudget}-call budget; progress recorded for the next run to resume`),
    { budgetStop: true });
  const scanApi = async (route, options) => {
    if (spent() >= scanBudget) throw budgetError();
    scanCalls += 1;
    return api(route, options);
  };
  const pulls = [];
  // The pool at any instant: the checkpoint's pool with this run's completed
  // reads replacing their PRs' entries. The fold and the persisted pool are
  // both built from it, so they never disagree.
  const poolView = () => {
    const view = { ...pool };
    for (const pull of pulls) {
      view[pull.number] = { u: pull.updated_at, events: pullEvents(pull, since), merge: poolMerge(pull) };
    }
    return view;
  };
  // Resume the fold from the checkpoint over every pooled and fresh event
  // after it, taking a copy of the state as it stands at `kNext` — the next
  // checkpoint. That copy's episodes are a prefix of the full fold's (a fold
  // only appends, and mutates only the open episode), so the merge counts the
  // full fold settles copy straight across.
  const fold = (view, kNext) => {
    const state = {
      episodes: [...checkpoint.finals, ...(checkpoint.at ? [checkpoint.at] : [])].map(cloneEpisode),
      active: null,
    };
    if (checkpoint.at) state.active = state.episodes.at(-1);
    const events = Object.values(view).flatMap(entry => entry.events)
      .filter(event => time(event.time) > time(k) && time(event.time) <= time(now))
      .sort(eventOrder);
    const cut = events.findIndex(event => time(event.time) > time(kNext));
    foldEvents(state, cut < 0 ? events : events.slice(0, cut));
    const settled = state.episodes.map(cloneEpisode);
    const open = Boolean(state.active);
    foldEvents(state, cut < 0 ? [] : events.slice(cut));
    attributeMerges(state.episodes,
      Object.entries(view).map(([pr, entry]) => [Number(pr), entry.merge]), now);
    settled.forEach((episode, i) => { episode.merged = [...state.episodes[i].merged]; });
    return {
      episodes: state.episodes,
      finals: open ? settled.slice(0, -1) : settled,
      at: open ? settled.at(-1) : null,
    };
  };
  // The record's `scan`: the checkpoint at `kNext`, and the pool of entries
  // still needed after it — a PR updated after it keeps its later events; an
  // incomplete run also keeps every merge stub, since the finals it settles
  // are not rendered and only the stub can re-land that count (#4629).
  const scanState = ({ k: kNext, at, finals, complete }, view) => {
    const kc = complete ? kNext : checkpoint.kc;
    const delta = finals.filter(episode => time(episode.end) > time(kc));
    const events = {};
    for (const [pr, entry] of Object.entries(view)) {
      if (entry.u && time(entry.u) > time(kNext)) {
        events[pr] = storeEntry({ ...entry,
          events: entry.events.filter(event => time(event.time) > time(kNext)) });
      } else if (entry.merge && !complete) {
        events[pr] = storeEntry({ merge: entry.merge });
      }
    }
    return { v: SCAN_POOL_VERSION, k: kNext, ...(kc !== kNext ? { kc } : {}),
      ...(delta.length ? { finals: delta } : {}), at: at || null, events };
  };
  // #7967: a reset wait can outlive the invoking shell, so the api helper may
  // wait only after this run's incomplete record is durable — stamped with
  // this run's time and naming the reset — through a write the REFUSED pool
  // cannot refuse: a graphql-pool refusal is made durable by a REST PATCH on
  // the core pool, and a core-pool refusal by an updateIssueComment mutation
  // on the graphql pool — the probe just showed which pool is exhausted, so
  // the write deliberately spends from the other one (W2). The payload rides
  // stdin (`gh api ... --input -`): the live record can exceed MAX_ARG_STRLEN,
  // which no `-f body=` argument can carry. The write goes through rawGh —
  // one bare `gh` call with no retry wrapper — and any failure vetoes the
  // wait, so the call gives up exactly as today. With no existing record
  // nothing stale can pose as current, so there is no create branch: the
  // give-up write below stays the run's only create. A dry-run preview
  // writes nothing: the veto leaves today's give-up, whose final write only
  // prints. The write carries the previous checkpoint unmoved plus the reads
  // this run has completed, so a run cut off mid-wait keeps its progress.
  if (api.rawGh && api.beforeResetWait !== undefined) {
    api.beforeResetWait = async (reset) => {
      if (process.argv.includes('--dry-run')) return false;
      const record = records[0];
      if (!record) return false;
      const body = render(previous, now, {
        at: now,
        reason: `a rate-limit refusal outlived its retries; the sweep is waiting for the ${reset.pool} quota reset`,
        quotaResetAt: reset.resetAt,
        quotaResetPool: reset.pool,
        observedAt: previousState?.observedAt,
      }, scanState({ k, at: checkpoint.at, finals: checkpoint.finals, complete: false }, poolView()));
      if (reset.pool === 'graphql') {
        // REST PATCH draws on core — not the exhausted graphql pool.
        if (!Number.isFinite(record.id)) return false;
        await api.rawGh(['api', `${root}/issues/comments/${record.id}`,
          '--method', 'PATCH', '--input', '-'], { body });
      } else {
        // The mutation draws on graphql — not the exhausted core pool.
        if (!record.node_id) return false;
        await api.rawGh(['api', 'graphql', '--input', '-'], {
          query: 'mutation ($id: ID!, $body: String!) { updateIssueComment(input: {id: $id, body: $body}) { clientMutationId } }',
          variables: { id: record.node_id, body },
        });
      }
      return true;
    };
  }
  let scanError;
  // The PRs this run had to read, oldest first — null until the listing is
  // whole, since only a whole listing names every PR still unread.
  let work = null;
  // Whether a listing came out a consistent snapshot; nothing settles until one
  // has (see LISTING_ATTEMPTS).
  let consistent = false;
  try {
    // Updated ordering includes old PRs receiving late reviews. The listing
    // stops at the checkpoint, never at GitHub's 1000-item search cap.
    const candidates = new Map();
    for (let attempt = 1; attempt <= LISTING_ATTEMPTS && !consistent; attempt++) {
      const served = new Set();
      consistent = true;
      for (let page = 1; ; page++) {
        const batch = await scanApi(`${root}/pulls?state=all&sort=updated&direction=desc&per_page=100&page=${page}`, { singlePage: true });
        let exhausted = false;
        for (const pull of batch) {
          if (time(pull.updated_at) <= time(k)) { exhausted = true; break; }
          if (served.has(pull.number)) consistent = false;
          served.add(pull.number);
          const known = candidates.get(pull.number);
          if (!known || time(pull.updated_at) > time(known.updated_at)) candidates.set(pull.number, pull);
        }
        if (exhausted || batch.length < 100) break;
      }
    }
    // A PR whose pooled stamp still matches has nothing new since its read.
    // The rest are read in creation order: every event on a PR is later than
    // the PR itself, so once every PR created by some instant is read, every
    // event up to that instant is known — and a stopped run can still advance
    // the checkpoint over what it finished. A PR with no creation time sorts
    // first; it blocks that advance until read.
    const created = pull => (Number.isFinite(time(pull.created_at)) ? time(pull.created_at) : -Infinity);
    work = [...candidates.values()].filter(pull => pool[pull.number]?.u !== pull.updated_at)
      .sort((a, b) => created(a) - created(b) || a.number - b.number);
    for (const pull of work) {
      // Peek the budget before the PR's read burst: a PR costs at least the
      // three artifact reads, and stopping here leaves no half-read PR.
      if (spent() + 3 > scanBudget) throw budgetError();
      const artifacts = [];
      for (const endpoint of [`pulls/${pull.number}/comments`, `issues/${pull.number}/comments`, `pulls/${pull.number}/reviews`]) {
        artifacts.push(...await scanApi(`${root}/${endpoint}?per_page=100`));
      }
      const evidence = require('./auto-gate.js').codexEvidence;
      const rows = artifacts.flatMap(a => evidence.completedCodexSummaryRows(a));
      const commitDates = {};
      const commits = new Set(artifacts.filter(a => a.user?.login === evidence.CODEX_REVIEWER)
        .map(a => a.commit_id || evidence.parseReviewedCommit(a.body || ""))
        .filter(sha => /^[0-9a-f]{7,40}$/i.test(sha || "") &&
          rows.some(row => sha.startsWith(row.commit) || row.commit.startsWith(sha))));
      for (const sha of commits) {
        const commit = await scanApi(`${root}/commits/${sha}`, { singlePage: true });
        commitDates[commit.sha || sha] = commit.commit?.committer?.date;
        if (!Number.isFinite(time(commitDates[commit.sha || sha]))) throw new Error(`Unreadable commit date: ${sha}`);
      }
      const headForcePushes = commits.size ? await readForcePushes(scanApi, repo, pull.number) : [];
      // Only a merged head can be counted, and only a proven update-branch
      // merge has a content head — the same proof the gate ran (#4238), so a
      // verdict bound to it covers the merge here exactly as it did there.
      const contentHead = Number.isFinite(time(pull.merged_at))
        ? await readUpdateBranchContentHead(scanApi, root, pull)
        : null;
      pulls.push({ ...pull, artifacts, commitDates, headForcePushes, contentHead });
    }
    if (!consistent) {
      throw new Error(`the PR listing shifted under all ${LISTING_ATTEMPTS} attempts; ` +
        'reads recorded, nothing settled until a listing holds still');
    }
  } catch (error) {
    scanError = error;
  }
  // A complete run has read or pooled every event after the checkpoint, so
  // everything older than the recompute window is settled and the checkpoint
  // advances to it. A stopped run settles history only up to just before the
  // oldest PR it left unread — a never-read PR and an old PR whose stamp moved
  // alike — and only when its listing was a whole, consistent snapshot and
  // every such PR has a creation time. Otherwise the checkpoint stays put and
  // the run persists only its completed reads. If the pool left behind
  // outgrows its cap, the window narrows until it fits (or reaches its floor,
  // kept regardless).
  const complete = !scanError;
  const read = new Set(pulls.map(pull => pull.number));
  const unread = (work || []).filter(pull => !read.has(pull.number));
  const settledTo = !consistent ? -Infinity
    : complete ? Infinity
    : work && unread.every(pull => Number.isFinite(time(pull.created_at)))
      ? Math.min(...unread.map(pull => time(pull.created_at))) - 1
      : -Infinity;
  const view = poolView();
  let folded;
  let scan;
  for (const window of RECOMPUTE_WINDOWS_MS) {
    const kNext = new Date(Math.max(time(k), Math.min(time(now) - window, settledTo))).toISOString();
    folded = fold(view, kNext);
    scan = scanState({ k: kNext, at: folded.at, finals: folded.finals, complete }, view);
    const size = JSON.stringify(scan.events).length;
    if (size <= POOL_MAX_CHARS) break;
    console.error(`codex-outage: the scan pool is ${size} characters past a ${window / 3600000}h window; ` +
      (window === RECOMPUTE_WINDOWS_MS.at(-1) ? 'keeping it at the floor window' : 'narrowing the window'));
  }
  const episodes = complete ? folded.episodes : previous;
  const incomplete = scanError && {
    at: now,
    reason: String(scanError.message || scanError).slice(0, 300),
    quotaResetAt: scanError.quotaResetAt,
    quotaResetPool: scanError.quotaResetPool,
    observedAt: previousState?.observedAt,
  };
  const body = render(episodes, now, incomplete, scan);
  if (complete && !episodes.length && !records.length) return null;
  if (records.length) {
    return api(`${root}/issues/comments/${records[0].id}`, { method: 'PATCH', body });
  }
  return api(`${root}/issues/${POLICY_ISSUE}/comments`, { method: 'POST', body });
}

const delay = (milliseconds) => new Promise((resolve) => setTimeout(resolve, milliseconds));

// Retries at the `gh api` boundary, where the failure classes that killed
// #4629's runs actually surface: a small bounded backoff, since the sweep is
// hourly and a dead window that outlasts it is degraded by sweep() anyway.
const GH_API_RETRY_DELAYS_MS = [2000, 8000, 30000];
// GitHub's rate-limit guidance: honor the returned retry timing — which `gh`
// does not surface on stderr — and otherwise wait at least a minute between
// retries; continuing at transport pace inside a secondary-limit window only
// extends the throttle.
const GH_API_RATE_LIMIT_MIN_DELAY_MS = 60000;

// #7967: a primary exhaustion is the one rate-limit window with a known
// recovery horizon — `gh api rate_limit` reports resources.<pool>.reset
// (unix seconds) and spends no quota itself (GitHub documents the endpoint
// as exempt from the REST API rate limit, so probing costs nothing). When a
// rate-limited call has outlived the bounded retries above, the sweep waits
// out that reset rather than degrading — inside bounds. The hard bound is a
// TOTAL SLEEP BUDGET, not a wall-clock deadline: every sleep the run takes —
// a reset wait, a fixed 2/8/30s back-off or 60s rate-limit floor, an honored
// Retry-After — is charged to one sum, capped at 15 minutes. A healthy scan
// keeps master's ordinary retry schedule at minute 20, 30 or 40 (observed
// scans run that long), and the worst added wall time a run can take is the
// budget — the same protection as a deadline, without removing retries from
// a scan that simply runs long. A sleep that would exceed the remaining
// budget does not start; the run gives up there, exactly as it does after
// the bounded retries run out. RESET_MAX_WAIT_MS still caps any single wait
// so one probe answer cannot eat the whole budget, and RESET_MARGIN_MS plus
// a small jitter lands the retry just past the reset second rather than on
// it.
const GH_API_RATE_LIMIT_RESET_MAX_WAIT_MS = 10 * 60 * 1000;
const GH_API_RATE_LIMIT_RESET_MARGIN_MS = 10 * 1000;
const GH_API_RATE_LIMIT_RESET_JITTER_MS = 5 * 1000;
const GH_API_SLEEP_BUDGET_MS = 15 * 60 * 1000;

function ghFailureText(error) {
  return [error?.stderr, error?.message].filter(Boolean).join('\n');
}

// gh answers HTTP rejections as "gh: <message> (HTTP <status>)" on stderr; a
// transport failure (dial timeout, ECONNRESET, EOF, DNS) carries no status.
function ghHttpStatus(error) {
  const match = /\bHTTP (\d{3})\b/i.exec(ghFailureText(error));
  return match ? Number(match[1]) : null;
}

function isGhRateLimit(error) {
  const status = ghHttpStatus(error);
  if (status === 429) return true;
  // GraphQL secondary limits can answer HTTP 200 with an errors payload — gh
  // exits nonzero with the error text and no `HTTP nnn` suffix, so the
  // message must classify with no status too; a bare transport failure never
  // carries it.
  if (status === null || status === 403) {
    return /rate limit|secondary|abuse detection|retry after/i.test(ghFailureText(error));
  }
  return false;
}

// GitHub computes expensive commit/diff representations lazily; a read that
// lands mid-generation answers 422 "taking too long to generate" — a transient
// timeout in the transport class, not a verdict on the read (#7605). The
// message names it, not the status: every other 422 (a validation failure)
// stays a verdict.
function isGhGenerationTimeout(error) {
  return ghHttpStatus(error) === 422 &&
    /taking too long to generate/i.test(ghFailureText(error));
}

// The quota probe for the give-up path in createGhApi. It consults the pool
// the refused call draws from — core for REST routes, graphql for the
// force-push timeline query — since each has its own budget and reset. It
// returns null — "name nothing" — when the answer cannot be read (the probe
// failed or its JSON is malformed) or when that pool is not exhausted:
// remaining > 0 means a secondary/abuse limit, whose duration GitHub does not
// publish. A readable primary exhaustion returns the reset instant as a UTC
// timestamp and how long a wait reaches it, margin included. Every failure
// inside the try — including a toISOString RangeError on an out-of-range
// reset — leaves the original error untouched (#7967).
function readRateLimitReset(execFileSync, now, pool) {
  try {
    const status = JSON.parse(execFileSync('gh', ['api', 'rate_limit'], { encoding: 'utf8' }));
    const resource = status?.resources?.[pool];
    if (resource?.remaining !== 0 || !Number.isFinite(resource?.reset)) return null;
    return { pool, resetAt: new Date(resource.reset * 1000).toISOString(),
      waitMs: resource.reset * 1000 + GH_API_RATE_LIMIT_RESET_MARGIN_MS - now() };
  } catch { return null; }
}

// gh does not print a Retry-After value on stderr, but if a refusal's text
// ever names one ("retry after 90 seconds"), honor it — bounded by the same
// single-wait ceiling as a reset wait so a stray number cannot eat the whole
// sleep budget. The unit is required: "retry after" followed by a date or
// any bare number names no duration and must not read as one.
function ghRetryAfterMs(error) {
  const match = /retry[-\s]?after[^\d]{0,20}(\d{1,6})\s*(?:seconds?|secs?|s)\b/i.exec(ghFailureText(error));
  return match ? Math.min(Number(match[1]) * 1000, GH_API_RATE_LIMIT_RESET_MAX_WAIT_MS) : 0;
}

function isRetryableGhFailure(error, method) {
  // The record-create POST is the one non-idempotent call. Only a rate-limit
  // refusal is a definitive "nothing was created" worth replaying — the gate's
  // isDefinitiveRateLimitResponse convention: even a 5xx answer can report a
  // committed create, and a duplicate record fails every later sweep on
  // "Multiple outage records". Any other POST failure exits; the next hourly
  // run creates the record.
  if (method === 'POST') return isGhRateLimit(error);
  const status = ghHttpStatus(error);
  // No HTTP answer: a transport error, or a body that reached us unreadable
  // (empty or cut mid-payload — the SyntaxError JSON.parse throws). Safe to
  // replay for reads and the idempotent PATCH.
  if (status === null) return true;
  // Any other answered 4xx is a verdict, not a flap — except the
  // lazy-generation 422, which retries on the transport schedule (#7605).
  return status >= 500 || status === 408 || isGhRateLimit(error) || isGhGenerationTimeout(error);
}

// The sweep's gh-backed route helper. execFileSync, sleep and the clock are
// injectable so the retry policy is pinned by tests without a live gh. One
// transient failure inside the multi-hundred-call scan must not kill the run;
// a failure that outlives the bounded backoff rethrows for sweep() to degrade
// on — unless it is a rate-limit refusal whose pool reset fits inside the run
// sleep budget, and only after this run's incomplete record has been made
// durable (#7967).
function createGhApi({ execFileSync, sleep = delay, delays = GH_API_RETRY_DELAYS_MS,
  now = Date.now, rateLimitResetBoundMs = GH_API_RATE_LIMIT_RESET_MAX_WAIT_MS,
  sleepBudgetMs = GH_API_SLEEP_BUDGET_MS,
  jitter = () => Math.floor(Math.random() * (GH_API_RATE_LIMIT_RESET_JITTER_MS + 1)),
  log = console.error }) {
  // Every request gh makes for this api, counted where it is made: each
  // attempt a retry repeats, and each page `--paginate` fetches — so the
  // sweep's scan budget charges what the quota actually spends (#8138
  // review). The rate_limit probe is exempt from the quota and stays out.
  let requests = 0;
  const run = (route, options) => {
    requests += 1;
    if (options.query) {
      const args = ['api', 'graphql', '-f', `query=${options.query}`];
      for (const [key, value] of Object.entries(options.variables)) args.push('-F', `${key}=${value}`);
      return JSON.parse(execFileSync('gh', args, { encoding: 'utf8', maxBuffer: 64 * 1024 * 1024 }));
    }
    const args = ['api', route];
    if (options.method) args.push('--method', options.method, '--input', '-');
    // `@json` prints each page as one JSON-array line, so a completed read
    // emits at least `[]` — empty stdout can only be a body that never
    // reached us, and a non-array page an error document. `.[] | @json`
    // printed nothing for an empty collection, which read identically to a
    // dropped response and could have blinded the record read into a
    // duplicate POST (#4629 review).
    else if (!options.singlePage) args.push('--paginate', '--jq', '@json');
    const output = execFileSync('gh', args, {
      encoding: 'utf8', maxBuffer: 64 * 1024 * 1024,
      input: options.method ? JSON.stringify({ body: options.body }) : undefined,
    });
    if (!options.method && !options.singlePage) {
      const text = output.trim();
      if (!text) throw new SyntaxError(`gh api --paginate produced no output for ${route}`);
      const pages = text.split('\n').map(line => JSON.parse(line));
      requests += pages.length - 1;
      if (pages.some(page => !Array.isArray(page))) {
        throw new Error(`gh api --paginate returned a non-collection page for ${route}`);
      }
      return pages.flat();
    }
    return JSON.parse(output);
  };
  // One shared sleep budget for the run's ADDED sleeps — the ones master's
  // own schedule would never take — capped at ~15 minutes (#7967 X1). A
  // reset wait is added sleep and always charges; so is the part of an
  // honored Retry-After above master's own floor. But the budget never
  // vetoes a sleep master's schedule would take: until the run's FIRST
  // reset wait the fixed back-offs (2/8/30/60s, the secondary-limit minute)
  // follow master's schedule untouched — a pathological hour of
  // recoverable refusals keeps master's retries rather than giving up
  // where master would have slept and written "complete" (#7967 Y1). Once
  // the run has waited a reset out, every later sleep — master's own
  // included — charges to the budget, so the total stays at most master's
  // own plus the budget. A sleep the budget cannot pay does not start; the
  // call gives up exactly as it does when the bounded retries run out. Each
  // distinct reset instant is also waited at most once — a re-refused
  // retry after a wait gives up rather than waiting the same window out
  // twice.
  let sleepBudgetRemainingMs = sleepBudgetMs;
  let tookResetWait = false;
  const waitedResets = new Set();
  const api = async (route, options = {}) => {
    if (options.method && process.argv.includes('--dry-run')) {
      console.log(options.body);
      return null;
    }
    for (let attempt = 0; ; attempt++) {
      try {
        return run(route, options);
      } catch (error) {
        // Every rate-limit give-up probes the quota once — the pool this
        // call draws from names its own recovery instant, and a readable
        // reset lands on the error's own fields so the record can name the
        // pool and instant whichever bound triggered the give-up (#7967
        // X2). At the retries-spent give-up on a scan call, a reset whose
        // wait fits inside the per-wait bound and the remaining sleep
        // budget is waited out — but only after beforeResetWait has made
        // this run's incomplete record durable: the wait may outlive the
        // invoker (Master Health Watch's hourly task runs this script in an
        // agent shell af reaps at end of turn), and a cut run must never
        // leave the previous sweep's record posing as current. A missing or
        // failed durability write vetoes the wait. The final record write
        // never takes a reset wait — it keeps master's own retry schedule
        // only (#7967 X3). A budget-exhausted give-up probes the same way
        // below; a probe answer that cannot be read names nothing.
        if (isGhRateLimit(error) && attempt >= delays.length) {
          const reset = readRateLimitReset(execFileSync, now, options.query ? 'graphql' : 'core');
          const waitMs = reset ? reset.waitMs + jitter() : 0;
          if (!options.method && reset && waitMs > 0
              && waitMs <= Math.min(rateLimitResetBoundMs, sleepBudgetRemainingMs)
              && !waitedResets.has(reset.resetAt)) {
            let durable = false;
            try {
              durable = api.beforeResetWait && await api.beforeResetWait(reset);
            } catch { durable = false; }
            if (durable) {
              waitedResets.add(reset.resetAt);
              tookResetWait = true;
              const detail = String(error?.stderr || error?.message || error).trim().split('\n').pop().slice(0, 200);
              log(`codex-outage: gh api ${options.query ? 'graphql' : route} rate-limited (${detail}); ` +
                `the ${reset.pool} quota is exhausted until ${reset.resetAt} — the incomplete record is durable; ` +
                `waiting ${waitMs}ms for the reset`);
              await sleep(waitMs);
              sleepBudgetRemainingMs -= waitMs;
              // The waited retry behaves like a fresh call: a full transient
              // schedule, while the reset it just waited out cannot be waited
              // again (waitedResets above).
              attempt = -1;
              continue;
            }
          }
          if (reset) {
            error.quotaResetAt = reset.resetAt;
            error.quotaResetPool = reset.pool;
          }
        }
        if (!isRetryableGhFailure(error, options.method) || attempt >= delays.length) throw error;
        const waitMs = isGhRateLimit(error)
          ? Math.max(delays[attempt], GH_API_RATE_LIMIT_MIN_DELAY_MS, ghRetryAfterMs(error))
          : delays[attempt];
        // The budget never vetoes a sleep master's own schedule would take:
        // until the run's first reset wait, the fixed back-offs and the
        // secondary-limit minute are master's own and charge nothing —
        // only sleep beyond master's (a surfaced retry delay above its
        // floor) counts here. Once the run has waited, every later sleep is
        // charged whole. A sleep the remaining budget cannot pay gives up
        // now — and when the refusal is a rate limit that IS a rate-limit
        // give-up, so it probes once first: the record still names the
        // reset exactly as the retries-spent give-up does.
        const mastersWaitMs = isGhRateLimit(error)
          ? Math.max(delays[attempt], GH_API_RATE_LIMIT_MIN_DELAY_MS)
          : delays[attempt];
        const chargeMs = tookResetWait ? waitMs : waitMs - mastersWaitMs;
        if (chargeMs > sleepBudgetRemainingMs) {
          if (isGhRateLimit(error)) {
            const reset = readRateLimitReset(execFileSync, now, options.query ? 'graphql' : 'core');
            if (reset) {
              error.quotaResetAt = reset.resetAt;
              error.quotaResetPool = reset.pool;
            }
          }
          log(`codex-outage: gh api ${options.query ? 'graphql' : route} — ` +
            `the ${chargeMs}ms added sleep would exceed the ${sleepBudgetMs / 60000}min sleep budget; giving up`);
          throw error;
        }
        const detail = String(error?.stderr || error?.message || error).trim().split('\n').pop().slice(0, 200);
        log(`codex-outage: gh api ${options.query ? 'graphql' : route} failed (${detail}); retrying in ${waitMs}ms`);
        await sleep(waitMs);
        sleepBudgetRemainingMs -= chargeMs;
      }
    }
  };
  // rawGh is the bare executor for the pre-wait durability write (#7967): one
  // `gh` call outside the retry wrapper, so a failed write vetoes the wait
  // instead of nesting it. A payload rides stdin (`gh api ... --input -`),
  // which is how the write carries a record body past MAX_ARG_STRLEN.
  // beforeResetWait stays null — no wait is ever taken — until sweep()
  // installs it after reading the record.
  api.rawGh = (args, payload) => JSON.parse(execFileSync('gh', args, {
    encoding: 'utf8', maxBuffer: 64 * 1024 * 1024,
    input: payload ? JSON.stringify(payload) : undefined,
  }));
  api.beforeResetWait = null;
  Object.defineProperty(api, 'requests', { get: () => requests });
  return api;
}

if (require.main === module) {
  const { execFileSync } = require('node:child_process');
  const api = createGhApi({ execFileSync });
  sweep(api, process.argv[2] || 'sachiniyer/agent-factory')
    .then(record => { if (!process.argv.includes('--dry-run')) console.log(record?.html_url || 'No Codex outage observed'); })
    .catch(error => { console.error(error); process.exitCode = 1; });
}
module.exports = { aggregate, render, readRecord, sweep, gateNotice, createGhApi };

// Master Health Watch owns this one comment on the policy issue. The gate only
// reads it; availability here never substitutes for its per-head evidence.
const POLICY_ISSUE = 3932;
const MARKER = '<!-- codex-reviewer-outage:v1 ';
// Bootstrap includes the evidence window on #3932. Later sweeps retain closed
// episodes only after their recovery leaves the 24h recompute window. Episodes
// after the last frozen recovery are rebuilt, so classifier fixes can discover
// earlier evidence without letting the rolling scan duplicate older outages.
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
// a real verdict (recovery evidence) or a reviewer-unavailable notice. The
// sweep tags each event with the PR number (`p`) so the durable event pool in
// the record can replace one PR's earlier snapshot when it is rescanned rather
// than duplicating it (#8138).
function pullEvents(pull, now, since) {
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
      if (!Number.isFinite(at) || at > time(now) || at < time(since)) continue;
      events.push({ ...response, url: artifact.html_url, body: eventBody, p: pull.number });
    }
  }
  return events;
}

// The merge-attribution inputs for one PR, persisted in its pool entry: the
// qualifying notice times and whether a covering verdict beat the merge —
// everything a later fold needs to re-place the count on rebuilt boundaries
// (#8138 review). Computed once, at read time, against the raw artifacts.
function mergeEvidence(pull) {
  const merged = time(pull.merged_at);
  if (!Number.isFinite(merged)) return null;
  const evidence = require('./auto-gate.js').codexEvidence;
  const artifacts = (pull.artifacts || []).filter(a => a.user?.login === evidence.CODEX_REVIEWER);
  const notices = artifacts.filter(a => evidence.isCodexUsageLimitArtifact(a))
    .map(a => a.created_at || a.submitted_at || a.updated_at)
    .filter(at => Number.isFinite(time(at)) && time(at) <= merged);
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

// extraEvents carries the events an earlier covering run already settled
// (#8138): the record stores them pooled so the fold below sees the same
// stream a full rescan would, without re-reading the covered PRs.
// pooledMerges carries those PRs' persisted merge-attribution inputs so the
// count re-lands on the rebuilt boundaries; storedMerged is the fallback for
// covered PRs whose records predate the pool — keyed to the attributed
// episode's start, a rebuilt episode holding that start inherits the count.
function aggregate(pulls, now = new Date().toISOString(), since = SCAN_SINCE,
  frozen = [], extraEvents = [], storedMerged = {}, pooledMerges = {}) {
  const events = [];
  for (const event of extraEvents) {
    const at = time(event.time);
    if (Number.isFinite(at) && at <= time(now) && at >= time(since)) events.push(event);
  }
  for (const pull of pulls) events.push(...pullEvents(pull, now, since));
  // Verdict wins a timestamp tie. A real verdict is recovery even if it reports
  // findings; recovery means review capacity returned, not that the code is clean.
  events.sort((a, b) =>
    time(a.time) - time(b.time) ||
    Number(!!a.verdict) - Number(!!b.verdict) ||
    Number(a.kind === 'unrecognised') - Number(b.kind === 'unrecognised'));
  // Keep frozen episode boundaries, but include them in merge attribution.
  const episodes = frozen.map(episode => ({ ...episode, merged: [...episode.merged] }));
  let active;
  for (const event of events) {
    if (event.verdict) {
      if (active) {
        active.end = event.time;
        active.recovery = event.url;
        active = null;
      }
    } else {
      // An unrecognised Codex response strongly says that no review happened,
      // but by itself is weak evidence of a repository-wide outage. It extends
      // an episode opened by a known limit/failure and never opens one alone.
      if (!active && event.kind === 'unrecognised') continue;
      if (!active) {
        active = { start: event.time, end: null, latest: null, merged: [], causes: [] };
        episodes.push(active);
      }
      if (!active.causes.includes(event.kind)) active.causes.push(event.kind);
      active.latest = { time: event.time, url: event.url, body: event.body, kind: event.kind };
    }
  }
  for (const pull of pulls) {
    const merged = time(pull.merged_at);
    if (!Number.isFinite(merged) || merged > time(now)) continue;
    // Replace this scanned PR's prior attribution, including in frozen history.
    // Unscanned PRs retain their recorded counts.
    for (const episode of episodes) episode.merged = episode.merged.filter(n => n !== pull.number);
    // #3932's reconstruction: an observed limit before merge and no verdict
    // covering the merged head at that time. Late reviews cannot erase a merge.
    // "Covering" admits the same head names the gate accepted at merge time
    // (#4238): the sweep stores updateBranchContentHead's proof on
    // pull.contentHead, and evidenceHeadShasFor keeps this check and the gate's
    // on one equivalence (#4241) — a second copy would drift again.
    const inputs = mergeEvidence(pull);
    const attributed = attributeMerge(episodes, inputs.notices, merged, now);
    if (attributed && !inputs.covered) attributed.merged.push(pull.number);
  }
  const scannedNumbers = new Set(pulls.map(pull => pull.number));
  // A covered PR this run did not rescan reattributes itself: its pool entry
  // carries the merge's inputs, so the count lands on the episode the rebuilt
  // boundaries actually hold — including when fresh evidence split the
  // episode it was first counted against.
  for (const [pr, merge] of Object.entries(pooledMerges)) {
    const number = Number(pr);
    if (scannedNumbers.has(number) || !merge) continue;
    const merged = time(merge.merged_at);
    if (!Number.isFinite(merged) || merged > time(now)) continue;
    const attributed = attributeMerge(episodes, merge.notices, merged, now);
    if (attributed && !merge.covered && !attributed.merged.includes(number)) {
      attributed.merged.push(number);
    }
  }
  // A PR this run did not rescan and whose pool entry predates merge evidence
  // keeps the attribution the last covering fold recorded (#8138): reattach it
  // to the rebuilt episode with the same start, or to the rebuilt episode
  // whose span absorbed that start.
  for (const [pr, start] of Object.entries(storedMerged)) {
    const number = Number(pr);
    if (scannedNumbers.has(number) || pooledMerges[pr]) continue;
    const target = episodes.find(episode => episode.start === start) ||
      [...episodes].reverse().find(episode =>
        time(episode.start) <= time(start) && time(start) <= time(episode.end || now));
    if (target) target.merged.push(number);
  }
  for (const episode of episodes) {
    episode.merged = [...new Set(episode.merged)].sort((a, b) => a - b);
  }
  return episodes;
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
      // A pooled event promoted to `latest` can arrive without its body — the
      // size bound strips bodies the written record didn't render (#8138).
      `> ${escapeCommentDelimiters(episode.latest.body || `(${causeLabel(episode.latest.kind)})`).replace(/\n/g, '\n> ')}`,
      `Degraded merges: ${episode.merged.length}${episode.merged.length ? ` (${episode.merged.map(n => `#${n}`).join(', ')})` : ''}.`,
      episode.end ? `Recovered: ${episode.end} — [first real verdict](${episode.recovery}). Final degraded-merge count: ${episode.merged.length}.`
        : incomplete ? `Status: unavailable as of ${horizon} (last complete observation).`
          : 'Status: unavailable.', '');
  }
  const json = JSON.stringify({
    episodes,
    observedAt: incomplete?.observedAt || now,
    // The durable cursor (#8138): how far the incremental scan has settled —
    // present on complete and incomplete records alike, and absent in records
    // written before it existed, which readRecord still parses fine.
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
// #8138: one run's scan cost is bounded. A fresh repo or a long coverage gap
// makes "all PRs updated since the last frozen recovery" far too many reads
// for the core quota hour the repo's other automation shares, so the scan
// stops after this many real `gh` invocations and the durable cursor below
// lets the next hourly run resume instead of restarting. Steady state — PRs
// updated since the last complete sweep plus the recompute window — is far
// smaller and fits with headroom.
const SWEEP_SCAN_CALL_BUDGET = 500;
// A pooled body exists only to re-render an episode's `latest` quote — the
// fold itself runs on times/kinds alone — so it stores a headline, not the
// whole artifact. Verdict events never render: they carry no body at all.
const POOLED_BODY_MAX_CHARS = 480;
// GitHub caps issue comments at 65,536 characters; the rendered record must
// stay below that or the write itself fails and the run loses everything.
// Leave margin for the prose around the JSON.
const RECORD_BODY_MAX_CHARS = 60000;
// Bump when codexEvidence's classification changes: the pool stores folded
// events, not raw artifacts, so a new classifier cannot re-derive them — a
// version mismatch re-collects the backlog once under the call budget.
const SCAN_POOL_VERSION = 2;

// The pool's compact wire shape — one entry per folded event on a covered PR:
// t = event time, u = artifact url, p = PR number, v = verdict flag,
// k = unavailable kind, b = folded body headline. A covered merged PR
// additionally carries the inputs its merge attribution needs — m = merged_at,
// n = qualifying notice times, c = covering-verdict flag — so a later fold
// re-places the count on rebuilt boundaries instead of re-reading the PR or
// trusting the stale start it was first attributed to.
const storeEvent = (event) => ({
  t: event.time, u: event.url, p: event.p,
  ...(event.verdict ? { v: 1 } : {}),
  ...(event.kind ? { k: event.kind } : {}),
  ...(event.body && !event.verdict ? { b: String(event.body).slice(0, POOLED_BODY_MAX_CHARS) } : {}),
});
const loadEvent = ({ t, u, p, v, k, b }) =>
  ({ time: t, url: u, p, verdict: !!v, kind: k, body: b });

async function sweep(api, repo, now = new Date().toISOString(), { scanBudget = SWEEP_SCAN_CALL_BUDGET } = {}) {
  const root = `repos/${repo}`;
  const comments = await api(`${root}/issues/${POLICY_ISSUE}/comments?per_page=100`);
  const records = comments.filter(c => readRecord(c));
  if (records.length > 1) throw new Error('Multiple outage records; reconcile before updating');
  const previousState = records.length ? readRecord(records[0]) : null;
  const previous = previousState?.episodes || [];
  const recomputeCutoff = time(now) - RECOMPUTE_WINDOW_MS;
  const isFrozen = episode => episode.end && time(episode.end) < recomputeCutoff;
  const frozen = previous.filter(isFrozen);
  const lastFrozen = frozen.at(-1);
  const since = lastFrozen?.end
    ? new Date(time(lastFrozen.end) + 1).toISOString()
    : SCAN_SINCE;
  // #8138: the durable cursor. `scan.reached` is an updated_at watermark —
  // every PR updated at or above it has been read and its folded events sit
  // in `scan.events`, keyed by PR number with the updated_at they were read
  // at so a bumped PR is re-read while a settled one is skipped. A record
  // without `scan` predates the cursor: if every episode is frozen its last
  // complete fold already accounted for the whole backlog, so coverage can be
  // claimed down to `since` (verbatim episodes carry it; events on those PRs
  // cannot change detection). A non-frozen episode must instead be
  // re-collected from live reads — nothing was pooled — so coverage starts at
  // `now` (nothing claimed) and the backlog drains under the call budget.
  // An incomplete record's `observedAt` is still its last complete fold, so
  // the all-frozen claim holds on incomplete records too. A pool written by a
  // different classifier version stores events it can no longer re-derive:
  // ignore it and re-collect (the all-frozen claim still stands — those
  // episodes are verbatim and need no events).
  const prevScan = previousState?.scan;
  const usableScan = prevScan?.v === SCAN_POOL_VERSION ? prevScan : null;
  const allFrozen = previous.every(isFrozen);
  const claimed = usableScan?.reached ||
    (previousState && allFrozen ? since : now);
  const reached = time(claimed) ? claimed : now;
  // While backlog remains (reached > since) every in-range PR is a first read,
  // so the freshness bound sits at the horizon; once covered, it relaxes to
  // the recompute window below the last complete observation.
  const scanBound = time(reached) <= time(since)
    ? new Date(time(previousState?.observedAt || now) - RECOMPUTE_WINDOW_MS).toISOString()
    : since;
  const pool = {};
  for (const [pr, entry] of Object.entries(usableScan?.events || {})) {
    const number = Number(pr);
    if (Number.isInteger(number)) {
      pool[number] = {
        u: entry.u,
        merge: entry.m ? { merged_at: entry.m, notices: entry.n || [], covered: !!entry.c } : null,
        // Events below `since` are already frozen into verbatim history and
        // can never fold again — carrying them is dead weight.
        events: (entry.e || []).map(loadEvent).filter(event => time(event.time) >= time(since)),
      };
    }
  }
  // Degraded-merge counts on PRs the scan skips must survive the rebuild:
  // persist last record's attribution so aggregate can reattach it.
  const storedMerged = {};
  for (const episode of previous) {
    for (const pr of episode.merged || []) storedMerged[pr] = episode.start;
  }
  // The budget charges every `gh api` the scan makes — list pages, artifact
  // reads, commit reads, the graphql force-push timeline, the content-head
  // proof. Running out throws into the same incomplete-record path a dead
  // window takes (#8063), so the run degrades honestly instead of claiming a
  // clean read.
  let scanCalls = 0;
  const budgetError = () => Object.assign(
    new Error(`scan stopped at the ${scanBudget}-call budget; progress recorded for the next run to resume`),
    { budgetStop: true });
  const scanApi = async (route, options) => {
    if (scanCalls >= scanBudget) throw budgetError();
    scanCalls += 1;
    return api(route, options);
  };
  const pulls = [];
  const scanned = new Set();
  let topStart = usableScan?.topStart || null;
  // The pool view at any instant: pre-run coverage with this run's completed
  // reads folded in. Callers bound it with boundedBody so the fold and the
  // persisted pool always agree.
  const poolView = () => {
    const view = { ...pool };
    for (const number of scanned) delete view[number];
    for (const pull of pulls) {
      view[pull.number] = { u: pull.updated_at, merge: mergeEvidence(pull), events: pullEvents(pull, now, since) };
    }
    return view;
  };
  const scanSnapshot = (reachedNow, mergedNow, view) => ({
    v: SCAN_POOL_VERSION, since, reached: reachedNow, topStart, merged: mergedNow,
    events: Object.fromEntries(Object.entries(view).map(([pr, entry]) =>
      [pr, { u: entry.u, e: entry.events.map(storeEvent),
        ...(entry.merge ? { m: entry.merge.merged_at,
          n: entry.merge.notices, ...(entry.merge.covered ? { c: 1 } : {}) } : {}) }])),
  });
  // Render with the record under the comment ceiling — an oversized write
  // fails and the run loses the cursor it just earned. Shrinking order:
  // pooled bodies no episode's `latest` needs, then whole coverage entries —
  // never bare events, whose loss would move episode boundaries while their
  // coverage stamps still claim the PRs settled. A dropped entry un-claims
  // via the watermark: `reached` lifts above its updated_at so the next run
  // re-collects it — coverage is `u` or the watermark, never an orphan.
  const mergedMap = (eps) => {
    const map = {};
    for (const episode of eps) {
      for (const pr of episode.merged || []) map[pr] = episode.start;
    }
    return map;
  };
  const boundedBody = (episodesNow, incompleteNow, reachedNow, view = poolView()) => {
    const snapshot = () => render(episodesNow, now, incompleteNow,
      scanSnapshot(reachedNow, mergedMap(episodesNow), view));
    let body = snapshot();
    let dropped = 0;
    if (body.length > RECORD_BODY_MAX_CHARS) {
      view = stripPoolBodies(view, episodesNow);
      for (;;) {
        body = snapshot();
        if (body.length <= RECORD_BODY_MAX_CHARS) break;
        const droppedU = dropLargestEntry(view);
        if (droppedU == null) break;
        dropped += 1;
        if (Number.isFinite(time(droppedU))) {
          reachedNow = new Date(Math.max(time(reachedNow), time(droppedU) + 1)).toISOString();
        }
      }
    }
    return { body, view, reached: reachedNow, dropped };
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
  // prints.
  if (api.rawGh && api.beforeResetWait !== undefined) {
    api.beforeResetWait = async (reset) => {
      if (process.argv.includes('--dry-run')) return false;
      const record = records[0];
      if (!record) return false;
      const body = boundedBody(previous, {
        at: now,
        reason: `a rate-limit refusal outlived its retries; the sweep is waiting for the ${reset.pool} quota reset`,
        quotaResetAt: reset.resetAt,
        quotaResetPool: reset.pool,
        observedAt: previousState?.observedAt,
      }, reached).body;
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
  let stopAt = null;
  try {
    // Updated ordering includes old PRs receiving late reviews. Stop only after
    // the active outage/last recovery; never cap a search at GitHub's 1000-item limit.
    for (let page = 1; ; page++) {
      const batch = await scanApi(`${root}/pulls?state=all&sort=updated&direction=desc&per_page=100&page=${page}`, { singlePage: true });
      if (page === 1 && batch.length) topStart = batch[0].updated_at;
      let exhausted = false;
      for (const pull of batch) {
        const updated = time(pull.updated_at);
        if (updated < time(since)) { exhausted = true; break; }
        const cached = pool[pull.number];
        const settled = (cached && cached.u === pull.updated_at) ||
          (updated < time(scanBound) && updated >= time(reached));
        if (settled) continue;
        // Peek the budget before the PR's read burst: a PR costs at least the
        // three artifact reads; stopping cleanly here keeps the watermark
        // contiguous rather than dying mid-PR on a fresh error.
        if (scanCalls + 3 > scanBudget) throw Object.assign(budgetError(), { stopUpdatedAt: pull.updated_at });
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
        scanned.add(pull.number);
      }
      if (exhausted || batch.length < 100 || time(batch.at(-1).updated_at) < time(since)) break;
    }
  } catch (error) {
    scanError = error;
    stopAt = error.stopUpdatedAt || null;
  }
  // The frontier only advances over contiguously covered history: a natural
  // finish means everything down to `since` is covered; a budget stop at a
  // pull means coverage above its updated_at, no further.
  const reachedOut = scanError
    ? (Number.isFinite(time(stopAt)) ? minTime(reached, new Date(time(stopAt) + 1).toISOString()) : reached)
    : minTime(reached, since);
  // Fold pooled coverage into the stream: re-scanned PRs replace their earlier
  // snapshot; skipped ones contribute what the covering run folded — events
  // and merge-attribution inputs alike. The fold consumes the same view the
  // record persists so the two never disagree, and boundedBody then shrinks
  // the pool — never bare events — until the body fits the comment ceiling.
  const incomplete = scanError && {
    at: now,
    reason: String(scanError.message || scanError).slice(0, 300),
    quotaResetAt: scanError.quotaResetAt,
    quotaResetPool: scanError.quotaResetPool,
    observedAt: previousState?.observedAt,
  };
  const view = poolView();
  const pooledEvents = () => Object.values(view).flatMap(entry => entry.events);
  const pooledMerges = () => Object.fromEntries(Object.entries(view)
    .filter(([, entry]) => entry.merge).map(([pr, entry]) => [pr, entry.merge]));
  const episodes = scanError ? previous
    : aggregate(pulls, now, since, frozen, pooledEvents(), storedMerged, pooledMerges());
  const { body } = boundedBody(episodes, incomplete, reachedOut, view);
  if (!scanError && !episodes.length && !records.length) return null;
  if (records.length) {
    return api(`${root}/issues/comments/${records[0].id}`, { method: 'PATCH', body });
  }
  return api(`${root}/issues/${POLICY_ISSUE}/comments`, { method: 'POST', body });
}

const minTime = (a, b) => (time(a) <= time(b) ? a : b);

// Strip pooled bodies the record doesn't render (#8138 review): the fold runs
// on times/kinds alone, and a pooled body is only read back when an event is
// promoted into an episode's `latest` quote. Keep the bodies the written
// episodes actually render; everything else falls back to its kind label.
function stripPoolBodies(view, episodes) {
  const keep = new Set();
  for (const episode of episodes) {
    if (episode.latest) keep.add(`${time(episode.latest.time)}|${episode.latest.url}`);
  }
  const trimmed = {};
  for (const [pr, entry] of Object.entries(view)) {
    // Identical events share an artifact — one surviving body per entry is
    // enough for the `latest` they could be promoted into.
    let keepIndex = -1;
    for (let i = entry.events.length - 1; i >= 0; i--) {
      if (keep.has(`${time(entry.events[i].time)}|${entry.events[i].url}`)) { keepIndex = i; break; }
    }
    trimmed[pr] = { ...entry,
      events: entry.events.map((event, i) =>
        i === keepIndex ? event : { ...event, body: undefined }) };
  }
  return trimmed;
}

// Remove the largest-serialized coverage entry and return its updated_at —
// the caller lifts the watermark above it so the next run re-collects the PR
// rather than settling it on evidence the record no longer holds.
function dropLargestEntry(view) {
  let best = null;
  for (const [pr, entry] of Object.entries(view)) {
    const size = entry.events.length +
      (entry.events || []).reduce((sum, event) => sum + String(event.body || '').length, 0);
    if (!best || size > best.size) best = { pr, u: entry.u, size };
  }
  if (!best) return null;
  delete view[best.pr];
  return best.u;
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
  const run = (route, options) => {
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

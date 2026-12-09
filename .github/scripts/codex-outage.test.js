const assert = require('node:assert/strict');
const test = require('node:test');
const { aggregate, render, readRecord, sweep, gateNotice, createGhApi } = require('./codex-outage.js');
const gate = require('./auto-gate.js');
const t = (hour) => `2026-09-05T${String(hour).padStart(2, '0')}:00:00.000Z`;
const tomorrow = (hour) => `2026-09-06T${String(hour).padStart(2, '0')}:00:00.000Z`;
const head = 'a'.repeat(40);
const limits = [
  'You have reached your Codex usage limits for code ' + 'reviews.',
  'Codex usage limits have been reached for code reviews. Please check with the admins of this repo to increase the limits by adding credits.',
  'You have reached your Codex usage limits.',
];
const environmentMissing = 'To use Codex here, [create an environment for this repo](https://chatgpt.com/codex/cloud/settings/environments).';
const findingBody =
  '**<sub><sub>![P2 Badge](https://img.shields.io/badge/P2-yellow?style=flat)</sub></sub>  ' +
  'Keep incomplete summary rows out of outage evidence**';
const comment = (hour, body, extra = {}) => ({ created_at: t(hour), body,
  user: { login: 'chatgpt-codex-connector[bot]' }, html_url: `https://example.com/${hour}`, ...extra });
const verdict = (hour, sha = head) => comment(hour, `Codex Review\nReviewed commit: \`${sha.slice(0, 10)}\``);
function fixture() {
  return [
    { number: 1, head: { sha: head }, merged_at: t(4), artifacts: [verdict(1), comment(2, limits[0]), comment(3, limits[1])] },
    { number: 2, head: { sha: head }, merged_at: t(4), artifacts: [comment(3, limits[2]), verdict(7)] },
    { number: 3, head: { sha: head }, merged_at: t(6), artifacts: [comment(4, limits[1]), verdict(5)] },
    { number: 4, head: { sha: head }, merged_at: t(10), artifacts: [comment(8, limits[2]), comment(9, limits[1])] },
    { number: 5, head: { sha: head }, merged_at: null, artifacts: [comment(11, limits[0], { user: { login: 'someone' } })] },
  ];
}
async function runRecordedSweep({ episodes, pulls, artifactsByRoute, now }) {
  let record = { id: 42, user: { login: 'sachiniyer' }, body: render(episodes, now) };
  const calls = [];
  const api = async (route, options = {}) => {
    calls.push(route);
    if (options.method === 'PATCH') {
      record = { ...record, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return [record];
    if (route.includes('/pulls?')) return pulls;
    const match = Object.entries(artifactsByRoute).find(([part]) => route.includes(part));
    return match?.[1] || [];
  };
  await sweep(api, 'owner/repo', now);
  return { calls, episodes: readRecord(record).episodes };
}
test('usage-limit predicate recognizes all three captured variants', () => {
  for (const body of limits) assert.equal(gate.codexEvidence.codexReportsReviewUsageLimit(body), true);
});
test('mixed history closes at first verdict, counts merged heads once, keeps recurrence', () => {
  const episodes = aggregate(fixture(), t(12));
  assert.deepEqual(episodes.map(e => [e.start, e.end, e.merged]), [
    [t(2), t(5), [2]], [t(8), null, [4]],
  ]);
  assert.equal(episodes[0].latest.time, t(4));
  const body = render(episodes, t(12));
  assert.match(body, /unavailable since 2026-09-05T08/);
  assert.match(body, /4.0h/);
  assert.match(body, /Recovered: 2026-09-05T05/);
  assert.deepEqual(readRecord({ body, user: { login: 'sachiniyer' } }).episodes, episodes);
  assert.equal(readRecord({ body, user: { login: 'someone' } }), null);
  assert.deepEqual(aggregate(fixture().reverse(), t(12)), episodes);
});
test('late verdict cannot cover an earlier merge and quoted notices do not start outages', () => {
  const pulls = [{ number: 1, head: { sha: head }, merged_at: t(4), artifacts: [
    comment(2, limits[1]), verdict(5), comment(6, `Codex Review\nReviewed commit: \`${head}\`\n${limits[0]}`),
  ] }];
  assert.deepEqual(aggregate(pulls, t(8)).map(e => [e.start, e.end, e.merged]), [[t(2), t(5), [1]]]);
});
test('sweep paginates both comment endpoints unfiltered, updates existing record', async () => {
  const calls = [];
  const existing = { id: 42, user: { login: 'sachiniyer' }, body: render([], t(1)) };
  const api = async (route, options = {}) => {
    calls.push([route, options]);
    if (options.method === 'PATCH') return { ...existing, body: options.body };
    if (route.includes('/issues/3932/comments')) return [existing];
    if (route.includes('/pulls?')) return [{ number: 2, updated_at: t(9), merged_at: t(8), head: { sha: head } }];
    if (route.endsWith('/pulls/2/comments?per_page=100')) return [comment(2, limits[1], { line: null, in_reply_to_id: 5 })];
    if (route.endsWith('/issues/2/comments?per_page=100')) return [comment(3, limits[2])];
    if (route.endsWith('/pulls/2/reviews?per_page=100')) return [];
    throw new Error(route);
  };
  await sweep(api, 'owner/repo', t(10));
  const write = calls.find(([, o]) => o.method === 'PATCH');
  assert.equal(write[0], 'repos/owner/repo/issues/comments/42');
  assert.match(write[1].body, /Degraded merges: 1/);
  assert.equal(calls.filter(([, o]) => o.method === 'POST').length, 0);
});
test('sweep recomputes a recent completed episode with the current classifier', async () => {
  const opener = comment(2, limits[1]);
  const usage = comment(3, limits[0], { html_url: 'https://example.com/real-usage-limit' });
  const finding = comment(4, findingBody, {
    html_url: 'https://example.com/stale-finding',
    pull_request_review_id: 5128730196,
    commit_id: head,
  });
  const recovery = verdict(5);
  const stale = {
    start: t(2),
    end: t(5),
    latest: { time: t(4), url: finding.html_url, body: finding.body, kind: 'unrecognised' },
    merged: [3984],
    causes: ['usage-limit', 'unrecognised'],
    recovery: recovery.html_url,
  };
  let record = {
    id: 42,
    user: { login: 'sachiniyer' },
    body: render([stale], t(6)),
  };
  const api = async (route, options = {}) => {
    if (options.method === 'PATCH') {
      record = { ...record, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return [record];
    if (route.includes('/pulls?')) return [{
      number: 3984, updated_at: t(9), merged_at: t(4), head: { sha: head },
    }];
    if (route.includes('/pulls/3984/comments')) return [finding];
    if (route.includes('/issues/3984/comments')) return [opener, usage];
    if (route.includes('/pulls/3984/reviews')) return [recovery];
    throw new Error(route);
  };

  await sweep(api, 'owner/repo', t(10));
  const [actual] = readRecord(record).episodes;
  assert.deepEqual(
    { start: actual.start, end: actual.end, merged: actual.merged, recovery: actual.recovery },
    { start: stale.start, end: stale.end, merged: stale.merged, recovery: stale.recovery },
  );
  assert.deepEqual(actual.causes, ['usage-limit']);
  assert.deepEqual(actual.latest, {
    time: t(3), url: usage.html_url, body: usage.body, kind: 'usage-limit',
  });
  assert.deepEqual(
    readRecord({ body: render([actual], t(10)), user: { login: 'sachiniyer' } }).episodes,
    [actual],
  );
});
test('recompute scan includes newly recognised evidence before the stored start', async () => {
  const now = '2026-09-06T00:30:00.001Z';
  const newlyRecognised = comment(1,
    'Codex Review: Something went wrong. Try again later by commenting "@codex review". Unknown error');
  const recentNotice = comment(3, limits[0]);
  const recentRecovery = verdict(5);
  const recent = {
    start: t(3), end: t(5),
    latest: { time: t(3), url: recentNotice.html_url, body: recentNotice.body, kind: 'usage-limit' },
    merged: [], causes: ['usage-limit'], recovery: recentRecovery.html_url,
  };
  const result = await runRecordedSweep({
    episodes: [recent],
    pulls: [
      { number: 2, updated_at: t(6), merged_at: null, head: { sha: head } },
      { number: 1, updated_at: t(1), merged_at: null, head: { sha: head } },
    ],
    artifactsByRoute: {
      '/issues/1/comments': [newlyRecognised],
      '/issues/2/comments': [recentNotice],
      '/pulls/2/reviews': [recentRecovery],
    },
    now,
  });

  assert.equal(result.episodes[0].start, t(1));
  assert.deepEqual(result.episodes[0].causes, ['failure', 'usage-limit']);
  assert.ok(result.calls.some(route => route.includes('/issues/1/comments')));
});
test('recompute scan recovers a missed episode after frozen history', async () => {
  const now = '2026-09-06T00:30:00.001Z';
  const frozenEnd = '2026-09-05T00:30:00.000Z';
  const frozen = {
    start: '2026-09-05T00:10:00.000Z', end: frozenEnd,
    latest: { time: '2026-09-05T00:20:00.000Z', url: 'frozen-notice', body: limits[0], kind: 'usage-limit' },
    merged: [], causes: ['usage-limit'], recovery: 'frozen-recovery',
  };
  const missedNotice = comment(1, limits[1]);
  const missedRecovery = verdict(2);
  const recentNotice = comment(3, limits[0]);
  const recentRecovery = verdict(5);
  const recent = {
    start: t(3), end: t(5),
    latest: { time: t(3), url: recentNotice.html_url, body: recentNotice.body, kind: 'usage-limit' },
    merged: [], causes: ['usage-limit'], recovery: recentRecovery.html_url,
  };
  const result = await runRecordedSweep({
    episodes: [frozen, recent],
    pulls: [
      { number: 3, updated_at: t(6), merged_at: null, head: { sha: head } },
      { number: 2, updated_at: t(2), merged_at: null, head: { sha: head } },
    ],
    artifactsByRoute: {
      '/issues/2/comments': [missedNotice],
      '/pulls/2/reviews': [missedRecovery],
      '/issues/3/comments': [recentNotice],
      '/pulls/3/reviews': [recentRecovery],
    },
    now,
  });

  assert.deepEqual(result.episodes.map(episode => [episode.start, episode.end]), [
    [frozen.start, frozen.end], [t(1), t(2)], [t(3), t(5)],
  ]);
});
test('recompute scan never re-aggregates frozen history', async () => {
  const now = '2026-09-06T00:30:00.001Z';
  const frozenNotice = comment(0, limits[0], {
    created_at: '2026-09-05T00:10:00.000Z', html_url: 'frozen-notice',
  });
  const frozenRecovery = verdict(0);
  frozenRecovery.created_at = '2026-09-05T00:30:00.000Z';
  frozenRecovery.html_url = 'frozen-recovery';
  const frozen = {
    start: frozenNotice.created_at, end: frozenRecovery.created_at,
    latest: {
      time: frozenNotice.created_at, url: frozenNotice.html_url,
      body: frozenNotice.body, kind: 'usage-limit',
    },
    merged: [], causes: ['usage-limit'], recovery: frozenRecovery.html_url,
  };
  const recentNotice = comment(3, limits[0]);
  const recentRecovery = verdict(5);
  const recent = {
    start: t(3), end: t(5),
    latest: { time: t(3), url: recentNotice.html_url, body: recentNotice.body, kind: 'usage-limit' },
    merged: [], causes: ['usage-limit'], recovery: recentRecovery.html_url,
  };
  const result = await runRecordedSweep({
    episodes: [frozen, recent],
    pulls: [
      { number: 2, updated_at: t(6), merged_at: null, head: { sha: head } },
      { number: 1, updated_at: t(6), merged_at: null, head: { sha: head } },
    ],
    artifactsByRoute: {
      '/issues/1/comments': [frozenNotice],
      '/pulls/1/reviews': [frozenRecovery],
      '/issues/2/comments': [recentNotice],
      '/pulls/2/reviews': [recentRecovery],
    },
    now,
  });

  assert.ok(result.calls.some(route => route.includes('/issues/1/comments')));
  assert.equal(result.episodes.filter(episode => episode.start === frozen.start).length, 1);
  assert.deepEqual(result.episodes[0], frozen);
});
test('gate duration uses shared record and falls back without changing policy', async () => {
  const episodes = aggregate(fixture(), t(12));
  const github = { rest: { issues: { listComments() {} } }, paginate: async () => [
    { body: render(episodes, t(12)), user: { login: 'sachiniyer' }, html_url: 'https://example.com/record' },
  ] };
  assert.match(await gateNotice({ github, context: { repo: {} }, since: t(9), now: t(12) }), /since .*08:00.*4.0h ago/);
  github.paginate = async () => { throw Error('offline'); };
  assert.match(await gateNotice({ github, context: { repo: {} }, since: t(9), now: t(12) }), /3.0h ago.*record unavailable/);
});
test('a failed sweep preserves the previous record; a first sweep creates only one', async () => {
  const writes = [];
  let record;
  let fail = false;
  // The #8138 cursor skips a PR whose updated_at is unchanged since its last
  // read, so the failing run bumps it to force the re-scan.
  let pullUpdated = t(9);
  const api = async (route, options = {}) => {
    if (options.method) {
      writes.push(options.method);
      record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record ? [record] : [];
    if (route.includes('/pulls?')) return [{ number: 2, updated_at: pullUpdated, merged_at: t(8), head: { sha: head } }];
    if (route.includes('/issues/2/comments')) {
      if (fail) throw Error('API read failed');
      return [comment(2, limits[1])];
    }
    return [];
  };
  await sweep(api, 'owner/repo', t(10));
  await sweep(api, 'owner/repo', t(11));
  assert.deepEqual(writes, ['POST', 'PATCH']);
  const previous = record.body;
  fail = true;
  pullUpdated = t(11);
  // A failed scan still writes (#4629): the record marks itself incomplete and
  // carries the previous episodes verbatim rather than posing as a clean read.
  await sweep(api, 'owner/repo', t(12));
  assert.deepEqual(writes, ['POST', 'PATCH', 'PATCH']);
  assert.match(record.body, /incomplete/i);
  assert.deepEqual(readRecord(record).episodes, readRecord({ body: previous, user: { login: 'sachiniyer' } }).episodes);
});
test('an expired completed episode is preserved after its artifacts leave scan history', async () => {
  let artifacts = [comment(2, limits[1])];
  let record;
  let pulls = [{ number: 2, updated_at: t(9), merged_at: t(4), head: { sha: head } }];
  const methods = [];
  const api = async (route, options = {}) => {
    if (options.method) {
      methods.push(options.method);
      record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record ? [record] : [];
    if (route.includes('/pulls?')) return pulls;
    return route.includes('/issues/2/comments') ? artifacts : [];
  };
  await sweep(api, 'owner/repo', t(5));
  assert.equal(readRecord(record).episodes[0].end, null);
  artifacts = [...artifacts, verdict(6), verdict(7)];
  // New artifacts only reach the sweep when the PR's updated_at moves (#8138).
  pulls = [{ number: 2, updated_at: t(7), merged_at: t(4), head: { sha: head } }];
  await sweep(api, 'owner/repo', t(8));
  const closed = readRecord(record).episodes;
  assert.equal(closed[0].end, t(6));
  assert.deepEqual(closed[0].merged, [2]);
  pulls = [];
  await sweep(api, 'owner/repo', tomorrow(7));
  assert.deepEqual(readRecord(record).episodes, closed);
  assert.deepEqual(methods, ['POST', 'PATCH', 'PATCH']);
});

test('#8138: a run stops at the call budget and records how far it got', async () => {
  // Four PRs, three artifact reads each: the list page plus two bursts fit a
  // 7-call budget; the third burst does not, so the run must stop with the
  // boundary recorded rather than a half-read PR.
  const pulls = [9, 8, 7, 6].map((hour, i) => ({
    number: i + 1, updated_at: t(hour), merged_at: null, head: { sha: head } }));
  const calls = [];
  let record;
  const api = async (route, options = {}) => {
    calls.push(route);
    if (options.method) {
      record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/pulls?')) return pulls;
    const match = /issues\/(\d+)\/comments/.exec(route);
    if (match) return [comment(2, limits[1])];
    return [];
  };
  await sweep(api, 'owner/repo', t(10), { scanBudget: 7 });
  // comments + list + 2 bursts = 9 calls; PR 3's burst never starts.
  assert.equal(calls.length, 9);
  assert.equal(calls.filter(r => /\/(3|4)\//.test(r)).length, 0, 'no call past the budget');
  assert.match(record.body, /incomplete/i, 'a budget-stopped run never claims complete');
  const state = readRecord(record);
  assert.ok(state.incomplete, 'the record marks the scan incomplete');
  assert.match(state.incomplete.reason, /budget/);
  // The checkpoint does not move on a stopped run: only its pool grows, by
  // the two PRs it finished reading.
  assert.equal(state.scan.k, '2026-09-04T23:59:59.999Z');
  assert.deepEqual(Object.keys(state.scan.events).sort(), ['1', '2'],
    'the two read PRs carry their folded events into the record');
  assert.equal(state.scan.events['1'].u, t(9));
  assert.equal(state.scan.events['1'].e[0].k, 'usage-limit');
});

test('#8138: the next run resumes from the cursor instead of restarting', async () => {
  // PR1 carries the episode's opening notice; PR2 closes it. PRs 3/4 only
  // become readable once the first run's cursor lets the second skip 1 and 2.
  const pulls = [9, 8, 7, 6].map((hour, i) => ({
    number: i + 1, updated_at: t(hour), merged_at: null, head: { sha: head } }));
  const artifacts = {
    1: [comment(2, limits[1])],
    2: [verdict(5)],
    3: [comment(3, limits[0])],
    4: [verdict(8)],
  };
  let calls = [];
  let record;
  const api = async (route, options = {}) => {
    calls.push(route);
    if (options.method) {
      record = { ...record, id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record ? [record] : [];
    if (route.includes('/pulls?')) return pulls;
    const match = /issues\/(\d+)\/comments/.exec(route);
    if (match) return artifacts[match[1]] || [];
    return [];
  };
  await sweep(api, 'owner/repo', t(10), { scanBudget: 7 });
  assert.ok(readRecord(record).incomplete);
  calls = [];
  // The second run needs only the list page plus the two unread bursts — the
  // cursor makes the settled PRs free. Without it every burst is re-read.
  await sweep(api, 'owner/repo', t(11), { scanBudget: 7 });
  assert.equal(calls.filter(r => /\/(1|2)\//.test(r)).length, 0,
    'settled PRs are not re-read');
  const state = readRecord(record);
  assert.ok(!state.incomplete, 'the resumed run completes');
  // The pooled notice from run 1 still opens the episode at t(2): the fold
  // sees the merged stream of pooled and fresh events.
  assert.deepEqual(state.episodes.map(e => [e.start, e.end]), [[t(2), t(5)]]);
  assert.equal(state.scan.k, '2026-09-04T23:59:59.999Z',
    'the recompute window still reaches below the scan floor, so the checkpoint stays at it');
  assert.deepEqual(Object.keys(state.scan.events).sort(), ['1', '2', '3', '4']);
});

test('#8138: a complete sweep still detects episodes as before', async () => {
  const pulls = [
    { number: 1, updated_at: t(9), merged_at: null, head: { sha: head } },
    { number: 2, updated_at: t(8), merged_at: null, head: { sha: head } },
  ];
  const artifacts = {
    1: [comment(2, limits[0]), verdict(5)],
    2: [comment(3, limits[1]), verdict(6)],
  };
  let record;
  const api = async (route, options = {}) => {
    if (options.method) {
      record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return [];
    if (route.includes('/pulls?')) return pulls;
    const match = /issues\/(\d+)\/comments/.exec(route);
    if (match) return artifacts[match[1]] || [];
    return [];
  };
  await sweep(api, 'owner/repo', t(10));
  const state = readRecord(record);
  assert.ok(!state.incomplete);
  assert.match(record.body, /Unavailable since 2026-09-05T02/);
  assert.match(record.body, /Recovered: 2026-09-05T05/);
  assert.deepEqual(state.episodes.map(e => [e.start, e.end]), [[t(2), t(5)]]);
  assert.ok(state.scan, 'the complete record carries the checkpoint');
  assert.equal(state.scan.k, '2026-09-04T23:59:59.999Z');
});

test('#8138: a merged PR read by a stopped run re-attributes from its pool entry — no re-read', async () => {
  // Run 1 reads PR 1 (merged) then exhausts its budget on PR 2, so PR 1's
  // merge attribution was never folded. Its pool entry persists the
  // attribution inputs (merged_at, notice times, covering-verdict flag), so
  // run 2 re-places the count without re-reading — re-reading every merged
  // prefix would starve the backlog under a constant budget (Codex review).
  const pulls = [
    { number: 1, updated_at: t(9), merged_at: t(4), head: { sha: head } },
    { number: 2, updated_at: t(8), merged_at: null, head: { sha: head } },
  ];
  const artifacts = { 1: [comment(2, limits[0])], 2: [] };
  let calls = [];
  let record;
  const api = async (route, options = {}) => {
    calls.push(route);
    if (options.method) {
      record = { ...record, id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record ? [record] : [];
    if (route.includes('/pulls?')) return pulls;
    const match = /issues\/(\d+)\/comments/.exec(route);
    if (match) return artifacts[match[1]] || [];
    return [];
  };
  await sweep(api, 'owner/repo', t(10), { scanBudget: 4 });
  const stopped = readRecord(record);
  assert.ok(stopped.incomplete);
  assert.deepEqual(stopped.scan.events['1'], {
    u: t(9), e: [{ t: t(2), u: 'https://example.com/2', k: 'usage-limit',
      b: limits[0] }], m: t(4), n: [t(2)] },
    'the stopped run persists the merge-attribution inputs with its coverage');
  calls = [];
  await sweep(api, 'owner/repo', t(11), { scanBudget: 4 });
  assert.ok(!calls.some(r => r.includes('/issues/1/comments')),
    'a constant budget must not re-read the settled merge — that starves the backlog');
  const state = readRecord(record);
  assert.ok(!state.incomplete, 'run 2 finishes the backlog on the same budget');
  assert.deepEqual(state.episodes[0].merged, [1],
    'the persisted inputs land the degraded-merge attribution');
});

test('#8138: a settled PR\'s merge reattributes when new evidence splits its episode', async () => {
  // Codex review repro: run 1 folds PR 2's merge into the 02:00–08:00
  // episode; run 2 discovers a verdict at 04:00 that splits it. The merge's
  // qualifying notice is at 05:00, so the count belongs to the 05:00–08:00
  // episode — not the one that merely inherited the old start.
  let pulls = [
    { number: 1, updated_at: t(9), merged_at: null, head: { sha: head } },
    { number: 2, updated_at: t(9), merged_at: t(6), head: { sha: head } },
  ];
  const artifacts = {
    1: [comment(2, limits[0]), verdict(8)],
    2: [comment(5, limits[0])],
    3: [verdict(4)],
  };
  let record;
  const api = async (route, options = {}) => {
    if (options.method) {
      record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record ? [record] : [];
    if (route.includes('/pulls?')) return pulls;
    const match = /issues\/(\d+)\/comments/.exec(route);
    if (match) return artifacts[match[1]] || [];
    return [];
  };
  await sweep(api, 'owner/repo', t(10));
  let state = readRecord(record);
  assert.deepEqual(state.episodes.map(e => [e.start, e.end]), [[t(2), t(8)]]);
  assert.deepEqual(state.episodes[0].merged, [2]);
  pulls = [{ number: 3, updated_at: t(9), merged_at: null, head: { sha: head } }, ...pulls];
  await sweep(api, 'owner/repo', t(11));
  state = readRecord(record);
  assert.deepEqual(state.episodes.map(e => [e.start, e.end]), [[t(2), t(4)], [t(5), t(8)]],
    'the newly seen verdict splits the episode');
  assert.deepEqual(state.episodes[1].merged, [2],
    'the count follows the episode holding the qualifying notice');
  assert.deepEqual(state.episodes[0].merged, [],
    'the earlier fragment does not inherit it');
});

test('#8138: a live-shaped record converges — one run settles it, and a quiet hour reads nothing', async () => {
  // #3932 on 2026-12-02: a complete record with no checkpoint, every episode
  // frozen, its history alone rendering past 65,536 characters. The v2 cursor
  // evicted every pooled entry to fit a 60k bound on such a record, so from
  // its second run every hour re-read the newest PRs to the budget and stayed
  // incomplete. The checkpoint must settle in one run, then read only change.
  const iso = ms => new Date(ms).toISOString();
  const observedAt = '2026-12-02T17:00:00.000Z';
  const frozen = Array.from({ length: 90 }, (_, i) => {
    const start = Date.parse('2026-09-06T00:00:00.000Z') + i * 6 * 3600e3;
    return { start: iso(start), end: iso(start + 600e3), merged: [],
      latest: { time: iso(start), url: `https://example.com/frozen/${i}`,
        body: `${limits[1]} ${'detail '.repeat(60)}` },
      recovery: `https://example.com/frozen-recovery/${i}` };
  });
  const legacy = render(frozen, observedAt);
  assert.ok(legacy.length > 65536, `history alone must pass the old bound: ${legacy.length}`);
  // A month of PRs, one an hour, newest first, each holding one verdict.
  const pulls = Array.from({ length: 24 * 30 }, (_, i) => {
    const updated = iso(Date.parse(observedAt) + 3600e3 - i * 3600e3);
    return { number: 9000 - i, created_at: updated, updated_at: updated, merged_at: null, head: { sha: head } };
  });
  let record = { id: 42, user: { login: 'sachiniyer' }, body: legacy };
  let reads = 0;
  const api = async (route, options = {}) => {
    if (options.method) { record = { ...record, body: options.body }; return record; }
    if (route.includes('/issues/3932/comments')) return [record];
    if (route.includes('/pulls?')) {
      const page = Number(/[?&]page=(\d+)/.exec(route)[1]);
      return pulls.slice((page - 1) * 100, page * 100);
    }
    const match = /\/issues\/(\d+)\/comments/.exec(route);
    if (!match) return [];
    reads += 1;
    const pull = pulls.find(p => p.number === Number(match[1]));
    return [comment(0, `Codex Review\nReviewed commit: \`${head.slice(0, 10)}\``,
      { created_at: pull.updated_at, html_url: `https://example.com/verdict/${pull.number}` })];
  };
  const run = async (at) => { reads = 0; await sweep(api, 'owner/repo', at); return readRecord(record); };
  const window = pulls.filter(p => Date.parse(p.updated_at) > Date.parse(observedAt) - 24 * 3600e3).length;
  const first = await run('2026-12-02T18:01:00.000Z');
  assert.ok(!first.incomplete, 'the first run completes');
  assert.equal(reads, window, 'it reads only the PRs inside the recompute window below observedAt');
  assert.deepEqual(first.episodes, frozen, 'frozen history is untouched, field for field');
  for (const hour of [19, 20, 21]) {
    const state = await run(`2026-12-02T${hour}:01:00.000Z`);
    assert.ok(!state.incomplete, `the ${hour}:01 run stays complete`);
    assert.equal(reads, 0, `the quiet ${hour}:01 run reads nothing`);
    assert.ok(Object.keys(state.scan.events).length < window, 'the pool holds the window, not the month');
  }
});

test('#8138: a pool over its cap narrows the recompute window — every stamp survives, and nothing moves', async () => {
  // Codex review repro shape: 40 unchanged PRs each carrying four long
  // usage-limit notices, far past the pool cap inside a 24h window. Shedding
  // pooled entries would turn a cache into a re-read loop, so the window
  // narrows instead: the checkpoint moves up until the pool fits, every PR
  // keeps its stamp, and the next run reads nothing yet rebuilds the
  // identical episode from the checkpoint.
  const pulls = Array.from({ length: 40 }, (_, i) => ({
    number: i + 1, updated_at: t(9), merged_at: null, head: { sha: head } }));
  let record;
  let reads = 0;
  const api = async (route, options = {}) => {
    if (options.method) {
      record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record ? [record] : [];
    if (route.includes('/pulls?')) return pulls;
    if (/issues\/\d+\/comments/.test(route)) {
      reads += 1;
      return Array.from({ length: 4 }, (_, j) => comment(2 + j, `${limits[0]}\n${'x'.repeat(4000)}`,
        { html_url: `https://example.com/${route}/${j}` }));
    }
    return [];
  };
  await sweep(api, 'owner/repo', t(10));
  const first = readRecord(record);
  assert.equal(first.episodes[0].start, t(2));
  assert.equal(first.scan.k, t(7), 'the window narrowed to 3h — the widest that fits');
  assert.equal(Object.keys(first.scan.events).length, 40, 'every read PR keeps its stamp');
  reads = 0;
  await sweep(api, 'owner/repo', t(11));
  assert.equal(reads, 0, 'stamped PRs are not read again');
  assert.deepEqual(readRecord(record).episodes, first.episodes, 'the rebuilt episode is identical');
});

test('#8138: the recompute window never narrows past its one-hour floor', async () => {
  // Every notice lands inside the last hour, so no window the ladder allows
  // fits the cap. The checkpoint still stops an hour below the clock — a read
  // racing a just-created artifact must not settle past an event it never
  // saw — and the oversized pool is kept whole rather than shedding a stamp.
  const at = minutes => `2026-09-05T09:${String(minutes).padStart(2, '0')}:00.000Z`;
  const pulls = Array.from({ length: 40 }, (_, i) => ({
    number: i + 1, updated_at: at(50), merged_at: null, head: { sha: head } }));
  let record;
  const api = async (route, options = {}) => {
    if (options.method) {
      record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record ? [record] : [];
    if (route.includes('/pulls?')) return pulls;
    if (/issues\/\d+\/comments/.test(route)) {
      return Array.from({ length: 4 }, (_, j) => comment(0, `${limits[0]}\n${'x'.repeat(4000)}`,
        { created_at: at(10 + j * 10), html_url: `https://example.com/${route}/${j}` }));
    }
    return [];
  };
  await sweep(api, 'owner/repo', t(10));
  const state = readRecord(record);
  assert.equal(state.scan.k, t(9), 'the checkpoint stops at the floor, an hour below the clock');
  assert.equal(Object.keys(state.scan.events).length, 40, 'and keeps every stamp');
});

test('#8138: an artifact stamped after the run reads its clock still reaches a later fold', async () => {
  // Codex review repro: the notice lands one second past this run's horizon,
  // so this run cannot fold it — and next hour the PR's stamp still matches,
  // so the pool must have kept the event rather than dropped it.
  const late = '2026-09-05T10:00:01.000Z';
  const pulls = [{ number: 1, updated_at: late, merged_at: null, head: { sha: head } }];
  let record = { id: 42, user: { login: 'sachiniyer' }, body: render([], t(9)) };
  let reads = 0;
  const api = async (route, options = {}) => {
    if (options.method) { record = { ...record, body: options.body }; return record; }
    if (route.includes('/issues/3932/comments')) return [record];
    if (route.includes('/pulls?')) return pulls;
    if (route.includes('/issues/1/comments')) {
      reads += 1;
      return [comment(10, limits[0], { created_at: late })];
    }
    return [];
  };
  await sweep(api, 'owner/repo', t(10));
  assert.deepEqual(readRecord(record).episodes, [], 'the run cannot see past its own clock');
  reads = 0;
  await sweep(api, 'owner/repo', t(11));
  assert.equal(reads, 0, 'the stamp matches, so the PR is not read again');
  assert.deepEqual(readRecord(record).episodes.map(e => [e.start, e.end]), [[late, null]],
    'the pooled event opens the episode a full fold opens');
});

test('#8138: a backlog drains in creation order on a constant budget — each stopped run advances the checkpoint', async () => {
  // Codex review repro: 400 unmerged PRs with distinct timestamps and four
  // short events each, on the default budget. A pool of every event since
  // the checkpoint outgrows its cap long before the backlog ends, so without
  // an advance every run re-reads the same prefix and never finishes. Reading
  // in creation order lets each stopped run settle what it finished.
  const iso = ms => new Date(ms).toISOString();
  const base = Date.parse('2026-09-06T00:00:00.000Z');
  const pulls = Array.from({ length: 400 }, (_, i) => {
    const created = base + i * 3600e3;
    const at = minutes => iso(created + minutes * 60e3);
    const artifacts = [5, 10, 20, 30].map(m => verdict(0)).map((a, j) => ({ ...a,
      created_at: at([5, 10, 20, 30][j]), html_url: `https://example.com/${i}/${j}` }));
    if (i % 50 === 7) artifacts.splice(1, 0, comment(0, limits[0], { created_at: at(7), html_url: `https://example.com/${i}/n` }));
    return { number: i + 1, created_at: at(0), updated_at: at(30), merged_at: null, head: { sha: head }, artifacts };
  });
  const byUpdated = [...pulls].sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at));
  let record = { id: 42, user: { login: 'sachiniyer' }, body: render([], '2026-09-04T00:00:00.000Z') };
  const reads = new Map();
  const api = async (route, options = {}) => {
    if (options.method) { record = { ...record, body: options.body }; return record; }
    if (route.includes('/issues/3932/comments')) return [record];
    if (route.includes('/pulls?')) {
      const page = Number(/[?&]page=(\d+)/.exec(route)[1]);
      return byUpdated.slice((page - 1) * 100, page * 100).map(({ artifacts, ...pull }) => pull);
    }
    const match = /\/issues\/(\d+)\/comments/.exec(route);
    if (!match) return [];
    reads.set(match[1], (reads.get(match[1]) || 0) + 1);
    return pulls[Number(match[1]) - 1].artifacts;
  };
  let clock = base + 402 * 3600e3 + 24 * 3600e3;
  let state;
  const ks = [];
  for (let run = 1; run <= 4; run++) {
    await sweep(api, 'owner/repo', iso(clock));
    state = readRecord(record);
    ks.push(state.scan.k);
    assert.ok(Object.keys(state.scan.events).length <= 2, `run ${run}: the pool holds only PRs straddling the checkpoint`);
    if (!state.incomplete) break;
    clock += 3600e3;
  }
  assert.ok(!state.incomplete, `the backlog finishes on a constant budget: ${ks.join(' → ')}`);
  assert.ok(ks.every((k, i) => i === 0 || Date.parse(k) > Date.parse(ks[i - 1])), 'every stopped run moved the checkpoint');
  assert.ok([...reads.values()].every(n => n === 1), 'no PR is read twice');
  assert.equal(reads.size, 400);
  assert.deepEqual(state.episodes, aggregate(pulls, iso(clock)));
});

test('#8138: a backlog inside the recompute window still drains — an oversized pool narrows the window, never drops a stamp', async () => {
  // Advisor repro: 400 PRs created a minute apart, all inside the 24h
  // window, four verdicts each. One budgeted run's reads outgrow the pool cap
  // while the window pins the checkpoint, so cutting the pool would re-read
  // the same prefix every run. The window narrows instead, the checkpoint
  // passes what the run finished, and no stamp is ever dropped.
  const iso = ms => new Date(ms).toISOString();
  const now0 = Date.parse('2026-09-10T12:00:00.000Z');
  const base = now0 - 3600e3 - 400 * 60e3;
  const pulls = Array.from({ length: 400 }, (_, i) => {
    const created = base + i * 60e3;
    const artifacts = [5, 10, 20, 30].map((s, j) => ({ ...verdict(0),
      created_at: iso(created + s * 1e3), html_url: `https://github.com/o/r/pull/${i + 1}#pullrequestreview-${i * 10 + j}` }));
    return { number: i + 1, created_at: iso(created), updated_at: iso(created + 30e3),
      merged_at: null, head: { sha: head }, artifacts };
  });
  const byUpdated = [...pulls].sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at));
  let record = { id: 42, user: { login: 'sachiniyer' }, body: render([], iso(now0)) };
  const reads = new Map();
  const api = async (route, options = {}) => {
    if (options.method) { record = { ...record, body: options.body }; return record; }
    if (route.includes('/issues/3932/comments')) return [record];
    if (route.includes('/pulls?')) {
      const page = Number(/[?&]page=(\d+)/.exec(route)[1]);
      return byUpdated.slice((page - 1) * 100, page * 100).map(({ artifacts, ...pull }) => pull);
    }
    const match = /\/issues\/(\d+)\/comments/.exec(route);
    if (!match) return [];
    reads.set(match[1], (reads.get(match[1]) || 0) + 1);
    return pulls[Number(match[1]) - 1].artifacts;
  };
  let clock = now0;
  let state;
  for (let run = 1; run <= 5; run++) {
    await sweep(api, 'owner/repo', iso(clock));
    state = readRecord(record);
    assert.ok(Date.parse(state.scan.k) <= clock - 3600e3, `run ${run}: the checkpoint stays an hour below the clock`);
    if (!state.incomplete) break;
    clock += 3600e3;
  }
  assert.ok(!state.incomplete, 'the in-window backlog finishes');
  assert.ok([...reads.values()].every(n => n === 1), 'no PR is read twice');
  assert.equal(reads.size, 400);
  assert.deepEqual(state.episodes, aggregate(pulls, iso(clock)));
});

test('#8138: a stopped run that settles a merged PR keeps its count on older history', async () => {
  // PR 1's notice sits in an episode a complete run has already settled; PR 1
  // merges a day later. A stopped run reads it and, reading in creation
  // order, advances the checkpoint past it — but that run renders the last
  // complete episodes, not its own fold. Only the pool's merge stub can carry
  // the count to the next complete run — and the stub must outlive a pool
  // version bump, since PR 1 now sits below the checkpoint and no listing
  // returns it again (Codex review on #8140).
  for (const bumped of [false, true]) {
    const pulls = [
      { number: 1, created_at: t(1), updated_at: t(2), merged_at: null, head: { sha: head } },
      { number: 2, created_at: t(1), updated_at: t(3), merged_at: null, head: { sha: head } },
    ];
    const artifacts = { 1: [comment(2, limits[0])], 2: [verdict(3)], 3: [verdict(0)] };
    let record;
    const api = async (route, options = {}) => {
      if (options.method) { record = { ...record, id: 42, user: { login: 'sachiniyer' }, body: options.body }; return record; }
      if (route.includes('/issues/3932/comments')) return record ? [record] : [];
      if (route.includes('/pulls?')) return [...pulls].sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at));
      const match = /\/issues\/(\d+)\/comments/.exec(route);
      return match ? artifacts[match[1]] || [] : [];
    };
    await sweep(api, 'owner/repo', tomorrow(4));
    assert.deepEqual(readRecord(record).episodes.map(e => [e.start, e.end, e.merged]), [[t(2), t(3), []]]);
    pulls[0].merged_at = tomorrow(5);
    pulls[0].updated_at = tomorrow(5);
    pulls.push({ number: 3, created_at: '2026-09-07T00:00:00.000Z', updated_at: '2026-09-07T00:00:00.000Z',
      merged_at: null, head: { sha: head } });
    await sweep(api, 'owner/repo', '2026-09-07T06:00:00.000Z', { scanBudget: 4 });
    const stopped = readRecord(record);
    assert.ok(stopped.incomplete, 'the budget stops the run before PR 3');
    assert.ok(Date.parse(stopped.scan.k) > Date.parse(tomorrow(5)), 'the checkpoint passed PR 1');
    assert.deepEqual(stopped.scan.events['1'], { m: tomorrow(5), n: [t(2)] }, 'PR 1 leaves only its merge stub');
    if (bumped) {
      const body = record.body.replace(/"v":3,/, '"v":2,');
      assert.notEqual(body, record.body, 'the fixture rewrites the stored pool version');
      record = { ...record, body };
    }
    await sweep(api, 'owner/repo', '2026-09-07T07:00:00.000Z');
    const state = readRecord(record);
    assert.ok(!state.incomplete);
    assert.deepEqual(state.episodes.map(e => [e.start, e.end, e.merged]), [[t(2), t(3), [1]]],
      `${bumped ? 'after a pool-version bump, ' : ''}the count lands on the settled episode, as a full fold attributes it`);
  }
});

test('#8138: a PR updated between listing pages is read by this run or the next, never settled over', async () => {
  // Captain Claude's S1: offset paging over sort=updated is not a snapshot.
  // PR X sits on page 2, never read; it is updated after page 1 is served, so
  // it jumps to page 1 and page 2 no longer holds it — the listing skips it
  // and serves the PR at the page boundary twice instead. X's old notice opens
  // an episode, so a checkpoint that settles over X's history without reading
  // it loses that episode for good. In the busy case every listing the first
  // run makes skips X: before each new listing, a hundred other PRs are
  // updated, pushing X back to page 2, and X moves again before page 2 is
  // served — so no listing of that run ever serves X.
  const iso = ms => new Date(ms).toISOString();
  const base = Date.parse('2026-09-06T00:00:00.000Z');
  for (const busy of [false, true]) {
    const pulls = Array.from({ length: 150 }, (_, i) => {
      const created = base + i * 3600e3;
      return { number: i + 1, created_at: iso(created), updated_at: iso(created + 30 * 60e3), merged_at: null,
        head: { sha: head }, artifacts: [{ ...verdict(0), created_at: iso(created + 10 * 60e3),
          html_url: `https://example.com/${i + 1}/verdict` }] };
    });
    const x = pulls[10];
    const notice = iso(Date.parse(x.created_at) + 20 * 60e3);
    x.artifacts.push(comment(0, limits[0], { created_at: notice, html_url: 'https://example.com/x/notice' }));
    const others = pulls.filter(pull => pull !== x).slice(0, 100);
    let clock = base + 175 * 3600e3;
    let run = 0;
    let moves = 0;
    let listings = 0;
    let stamp = 0;
    let record = { id: 42, user: { login: 'sachiniyer' }, body: render([], '2026-09-04T00:00:00.000Z') };
    const reads = new Map();
    const api = async (route, options = {}) => {
      if (options.method) { record = { ...record, body: options.body }; return record; }
      if (route.includes('/issues/3932/comments')) return [record];
      if (route.includes('/pulls?')) {
        const page = Number(/[?&]page=(\d+)/.exec(route)[1]);
        if (run === 1 && busy && page === 1 && listings++ > 0) {
          stamp += 60e3;
          for (const pull of others) pull.updated_at = iso(clock + stamp);
        }
        if (run === 1 && page === 2 && (busy || moves === 0)) {
          // Between page fetches, someone comments on X.
          moves += 1;
          stamp += 60e3;
          x.updated_at = iso(clock + stamp);
          x.artifacts.push(comment(0, 'thanks', { created_at: x.updated_at, user: { login: 'someone' } }));
        }
        return [...pulls].sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at))
          .slice((page - 1) * 100, page * 100).map(({ artifacts, ...pull }) => ({ ...pull }));
      }
      const match = /\/issues\/(\d+)\/comments/.exec(route);
      if (!match) return [];
      reads.set(Number(match[1]), (reads.get(Number(match[1])) || 0) + 1);
      return pulls[Number(match[1]) - 1].artifacts;
    };
    let state;
    for (run = 1; run <= 2; run++) {
      await sweep(api, 'owner/repo', iso(clock), { scanBudget: 100000 });
      state = readRecord(record);
      assert.ok(moves > 0, 'the fixture moved X mid-listing');
      assert.ok(Date.parse(state.scan.k) < Date.parse(notice) || reads.has(x.number),
        `${busy ? 'busy, ' : ''}run ${run}: the checkpoint (${state.scan.k}) passed X's notice without reading X`);
      if (busy && run === 1) {
        assert.ok(!reads.has(x.number), 'the busy fixture kept X out of every listing of run 1');
        assert.ok(state.incomplete, 'a run whose listings all shifted does not claim complete');
      }
      clock += 3600e3;
    }
    assert.ok(!state.incomplete, `${busy ? 'busy: ' : ''}the next run lists a snapshot and completes`);
    assert.ok(state.episodes.some(episode => episode.start === notice), "X's notice opens its episode");
    assert.deepEqual(state.episodes, aggregate(pulls, iso(clock - 3600e3)));
  }
});

test('#8138: a legacy record keeps the start of an episode still open across its recompute window', async () => {
  // Captain Claude's S2: a record from before the checkpoint starts it 24h
  // below observedAt — lowered to just before any episode still open there.
  // Without that lowering, the notice that opened the episode sits below the
  // checkpoint, its PR is never listed, and the rebuilt episode starts at the
  // next notice instead.
  const pulls = [
    { number: 1, created_at: t(1), updated_at: t(2), merged_at: null, head: { sha: head },
      artifacts: [comment(2, limits[0])] },
    { number: 2, created_at: tomorrow(2), updated_at: tomorrow(3), merged_at: null, head: { sha: head },
      artifacts: [comment(0, limits[1], { created_at: tomorrow(3), html_url: 'https://example.com/2/notice' })] },
    { number: 3, created_at: tomorrow(9), updated_at: tomorrow(10), merged_at: null, head: { sha: head },
      artifacts: [{ ...verdict(0), created_at: tomorrow(10), html_url: 'https://example.com/3/verdict' }] },
  ];
  const observedAt = tomorrow(12);
  const legacy = aggregate(pulls, observedAt);
  assert.deepEqual(legacy.map(e => [e.start, e.end]), [[t(2), tomorrow(10)]],
    'the episode opens below observedAt - 24h and closes above it');
  let record = { id: 42, user: { login: 'sachiniyer' }, body: render(legacy, observedAt) };
  assert.equal(readRecord(record).scan, undefined, 'the record predates the checkpoint');
  const api = async (route, options = {}) => {
    if (options.method) { record = { ...record, body: options.body }; return record; }
    if (route.includes('/issues/3932/comments')) return [record];
    if (route.includes('/pulls?')) {
      return [...pulls].sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at))
        .map(({ artifacts, ...pull }) => ({ ...pull }));
    }
    const match = /\/issues\/(\d+)\/comments/.exec(route);
    return match ? pulls[Number(match[1]) - 1].artifacts : [];
  };
  await sweep(api, 'owner/repo', tomorrow(13));
  const state = readRecord(record);
  assert.ok(!state.incomplete);
  assert.equal(state.episodes[0].start, t(2), 'the episode keeps its original start');
  assert.deepEqual(state.episodes, aggregate(pulls, tomorrow(13)));
});

// A seeded PRNG keeps the differential test below reproducible.
function mulberry32(seed) {
  return () => {
    seed = (seed + 0x6D2B79F5) | 0;
    let r = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    r = (r + Math.imul(r ^ (r >>> 7), 61 | r)) ^ r;
    return ((r ^ (r >>> 14)) >>> 0) / 4294967296;
  };
}

test('#8138: across random histories, budgets and run timings, the record equals a from-scratch fold', async () => {
  // The invariant every Codex finding on #8140 was a counterexample to: once
  // a run completes, the record's episodes deep-equal one aggregate() over
  // every PR. Histories grow as GitHub's do — each artifact lands at the
  // current instant on a new or an existing open PR and bumps its updated_at;
  // some runs read their clock just before the newest artifacts landed. Runs
  // also go through starved stretches — budgets too small to read a PR, for
  // longer than the recompute window — and listings that fail outright, which
  // is where a stopped run's checkpoint advance can go wrong.
  const iso = ms => new Date(ms).toISOString();
  const failure = 'Codex Review: Something went wrong. Try again later by commenting "@codex review". Unknown error';
  for (let seed = 1; seed <= 40; seed++) {
    const rand = mulberry32(seed);
    const pick = n => Math.floor(rand() * n);
    const pulls = [];
    let record = null;
    let listingFails = false;
    const api = async (route, options = {}) => {
      if (options.method) {
        record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
        return record;
      }
      if (route.includes('/issues/3932/comments')) return record ? [record] : [];
      if (route.includes('/pulls?')) {
        if (listingFails) throw new Error('gh: Server Error (HTTP 502)');
        const page = Number(/[?&]page=(\d+)/.exec(route)[1]);
        return [...pulls].sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at) || b.number - a.number)
          .slice((page - 1) * 100, page * 100).map(({ artifacts, ...pull }) => ({ ...pull }));
      }
      const match = /\/issues\/(\d+)\/comments/.exec(route);
      return match ? pulls.find(p => p.number === Number(match[1])).artifacts.map(a => ({ ...a })) : [];
    };
    let clock = Date.parse('2026-09-05T01:00:00.000Z');
    let artifactId = 0;
    let starved = 0;
    for (let step = 0; step < 60; step++) {
      clock += (5 + pick(240)) * 60e3;
      for (let n = pick(4); n > 0; n--) {
        let pull = pulls.length && rand() < 0.7 ? pulls[pick(pulls.length)] : null;
        if (!pull || pull.merged_at) {
          pull = { number: pulls.length + 1, created_at: iso(clock), updated_at: iso(clock),
            merged_at: null, head: { sha: head }, artifacts: [] };
          pulls.push(pull);
        }
        const roll = rand();
        const body = roll < 0.55 ? `Codex Review\nReviewed commit: \`${head.slice(0, 10)}\``
          : roll < 0.8 ? limits[pick(limits.length)] : roll < 0.93 ? failure : environmentMissing;
        pull.artifacts.push({ user: { login: 'chatgpt-codex-connector[bot]' }, created_at: iso(clock),
          body, html_url: `https://example.com/a/${++artifactId}` });
        pull.updated_at = iso(clock);
        if (rand() < 0.15) pull.merged_at = iso(clock);
      }
      if (!starved && rand() < 0.08) starved = 8 + pick(20);
      if (rand() < 0.7) {
        const at = iso(clock + (rand() < 0.2 ? -30e3 : 60e3));
        listingFails = rand() < 0.1;
        await sweep(api, 'owner/repo', at, { scanBudget: starved ? 1 + pick(4) : 4 + pick(40) });
        listingFails = false;
      }
      if (starved) starved -= 1;
    }
    // With the history frozen, a fixed small budget must finish: every run
    // completes or settles at least one PR for good, so the scan converges
    // rather than re-reading what an earlier run already read.
    let state;
    let runs = 0;
    do {
      clock += 60e3;
      await sweep(api, 'owner/repo', iso(clock), { scanBudget: 10 });
      state = record && readRecord(record);
      runs += 1;
    } while (state?.incomplete && runs <= pulls.length + 1);
    assert.ok(!state?.incomplete, `seed ${seed}: a 10-call budget finishes within ${runs} runs`);
    assert.deepEqual(state ? state.episodes : [], aggregate(pulls, iso(clock)), `seed ${seed}`);
  }
});

test('#8138: a pool written by another classifier version is re-collected', async () => {
  const pull = { number: 1, updated_at: t(9), merged_at: null, head: { sha: head } };
  const seed = { id: 42, user: { login: 'sachiniyer' }, body: null };
  let record = seed;
  const api = async (route, options = {}) => {
    if (options.method) {
      record = { ...record, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record.body ? [record] : [];
    if (route.includes('/pulls?')) return [pull];
    if (route.includes('/issues/1/comments')) return [comment(2, limits[0]), verdict(5)];
    return [];
  };
  await sweep(api, 'owner/repo', t(10));
  // Rewrite the stored pool under a foreign classifier version.
  const stale = readRecord(record);
  stale.scan.v = 999;
  const marker = '<!-- codex-reviewer-outage:v1 ';
  const cut = record.body.indexOf(' -->');
  record.body = record.body.slice(0, record.body.indexOf(marker) + marker.length) +
    JSON.stringify(stale) + record.body.slice(cut);
  let reads = 0;
  const counting = async (route, options = {}) => {
    if (/issues\/1\/comments/.test(route)) reads += 1;
    return api(route, options);
  };
  await sweep(counting, 'owner/repo', t(11));
  assert.ok(reads > 0, 'a foreign-version pool is not trusted — the PR is re-read');
});
test('transient failure starts an outage through the shared artifact predicate', () => {
  const failure = comment(2, 'Codex Review: Something went wrong. Try again later by commenting "@codex review". Unknown error');
  const pulls = [{ number: 3951, head: { sha: head }, merged_at: t(3), artifacts: [failure, verdict(4)] }];
  assert.deepEqual(aggregate(pulls, t(5)).map(e => [e.start, e.end, e.merged]), [[t(2), t(4), [3951]]]);
});

test('outage history records failure and quota causes without a false diagnosis', () => {
  const failure = comment(2, 'Codex Review: Something went wrong. Unknown error');
  const episodes = aggregate([{ number: 3953, head: { sha: head }, artifacts: [failure] }], t(5));
  assert.deepEqual(episodes[0].causes, ['failure']);
  assert.match(render(episodes, t(5)), /transient failure/);
  assert.doesNotMatch(render(episodes, t(5)), /limit notice|usage.limit/);
  const mixed = aggregate([{ number: 3953, head: { sha: head }, artifacts: [failure, comment(3, limits[0])] }], t(5));
  assert.deepEqual(mixed[0].causes, ['failure', 'usage-limit']);
  assert.equal(mixed[0].latest.kind, 'usage-limit');
  assert.match(render(mixed, t(5)), /transient failure, usage limit/);
});

test('an unrecognised response extends an outage but never opens an episode alone', () => {
  const unknown = comment(3, environmentMissing);
  const alone = [{ number: 3985, head: { sha: head }, merged_at: t(4), artifacts: [unknown] }];
  assert.deepEqual(aggregate(alone, t(5)), [], 'weak evidence must not open an outage or count a merge');

  const active = aggregate([{
    number: 3985,
    head: { sha: head },
    merged_at: t(4),
    artifacts: [comment(2, limits[0]), unknown],
  }], t(5));
  assert.equal(active.length, 1);
  assert.equal(active[0].start, t(2));
  assert.deepEqual(active[0].causes, ['usage-limit', 'unrecognised']);
  assert.deepEqual(active[0].merged, [3985]);
  assert.deepEqual(active[0].latest, {
    time: t(3), url: unknown.html_url, body: environmentMissing, kind: 'unrecognised',
  });
  assert.match(render(active, t(5)), /usage limit, unrecognised response/);

  const afterRecovery = aggregate([{
    number: 3985,
    head: { sha: head },
    merged_at: t(5),
    artifacts: [comment(2, limits[0]), verdict(3), comment(4, environmentMissing)],
  }], t(6));
  assert.deepEqual(afterRecovery.map(e => [e.start, e.end, e.merged]), [[t(2), t(3), []]]);
});

test('top-level inline findings never add outage evidence or degrade a merge', () => {
  const finding = comment(3, findingBody, {
    id: 3947119505,
    pull_request_review_id: 5128730196,
    commit_id: head,
  });
  const opener = comment(2, limits[0]);
  const episodes = aggregate([
    { number: 3985, head: { sha: head }, merged_at: null, artifacts: [opener] },
    { number: 3987, head: { sha: head }, merged_at: t(4), artifacts: [finding] },
  ], t(5));

  assert.deepEqual(episodes[0].causes, ['usage-limit']);
  assert.deepEqual(episodes[0].latest, {
    time: t(2), url: opener.html_url, body: limits[0], kind: 'usage-limit',
  });
  assert.deepEqual(episodes[0].merged, []);
  assert.equal(gate.codexEvidence.classifyCodexUnavailableArtifact(finding), null);
});

test('finding-shaped pull-review replies keep their body guard', () => {
  const reply = comment(3, findingBody, {
    pull_request_review_id: 5128730196,
    in_reply_to_id: 3947119505,
    commit_id: head,
  });

  assert.equal(gate.codexEvidence.classifyCodexUnavailableArtifact(reply), null);
  assert.deepEqual(
    gate.codexEvidence.classifyCodexUnavailableArtifact({ ...reply, body: limits[0] }),
    { kind: 'usage-limit' },
  );
});

test('summary status rows never add outage evidence or replace the latest notice', () => {
  const running = summaryArtifact([summaryRow(3, { status: 'Running' })]);
  const episodes = aggregate([{ number: 1, head: { sha: head }, artifacts: [comment(2, limits[0]), running] }], t(5));
  assert.deepEqual(episodes[0].causes, ['usage-limit']);
  assert.equal(episodes[0].latest.body, limits[0]);
});

test('outage records escape comment delimiters and round-trip their state', () => {
  const body = 'first --> second\n<!-- summary -->';
  const episodes = [{ start: t(2), end: null, merged: [], causes: ['unrecognised'],
    latest: { time: t(3), url: 'https://example.com/3', body, kind: 'unrecognised' } }];
  const rendered = render(episodes, t(4));
  assert.equal(rendered.slice(0, rendered.lastIndexOf(' -->')).includes('-->'), false);
  assert.deepEqual(readRecord({ body: rendered, user: { login: 'sachiniyer' } }).episodes, episodes);
});

test('pre-episode unrecognised evidence does not degrade a merge, but in-episode evidence does', () => {
  const before = comment(1, environmentMissing);
  const opener = comment(2, limits[0]);
  const inEpisode = comment(2, environmentMissing, { created_at: '2026-09-05T02:30:00.000Z' });
  const base = [
    { number: 1, head: { sha: head }, merged_at: t(3), artifacts: [before] },
    { number: 2, head: { sha: head }, merged_at: null, artifacts: [opener] },
  ];
  assert.deepEqual(aggregate(base, t(4))[0].merged, []);
  assert.deepEqual(aggregate([
    { ...base[0], artifacts: [before, inEpisode] }, base[1],
  ], t(4))[0].merged, [1]);
});

function summaryRow(hour, { status = 'Completed', commit = 'bbbbbbb' } = {}) {
  const timestamp = hour == null ? '' : `<relative-time datetime="${t(hour)}"></relative-time>`;
  return `| Code Review | ${status} ${timestamp} | \`${commit}\` | New commits |`;
}
function summaryArtifact(rows, extra = {}) {
  return comment(9, `<!-- codex-pull-request-review-summary -->\n## Codex Review Summary\n${rows.join('\n')}`, extra);
}
test('older-head completed summary rows recover outages at every row time', () => {
  const failure = comment(2, 'Codex Review: Something went wrong. Unknown error');
  const collect = artifacts => aggregate([{ number: 3953, head: { sha: head }, artifacts }], t(8));
  const summary = summaryArtifact([summaryRow(4)]);
  const proof = comment(3, "### 💡 Codex Review\n\nDidn't find any major issues.", { commit_id: "b".repeat(40), submitted_at: t(3), id: 3606 });
  const episodes = collect([failure, summary, proof]);
  assert.equal(episodes[0].end, t(4));
  assert.equal(episodes[0].recovery, summary.html_url);
  // Every row is an event: neither the first row nor the current head is special.
  const freshProof = { ...proof, id: 3607, created_at: t(6), submitted_at: t(6) };
  const multiple = collect([failure, proof, comment(5, limits[0]), freshProof, summaryArtifact([summaryRow(7), summaryRow(4)])]);
  assert.deepEqual(multiple.map(e => [e.start, e.end]), [[t(2), t(4)], [t(5), t(7)]]);
  for (const invalid of [
    summaryArtifact([summaryRow(4, { status: 'Running' })]),
    summaryArtifact([summaryRow(null)]),
    summaryArtifact([summaryRow(4, { commit: '' })]),
    summaryArtifact([summaryRow(4)], { user: { login: 'someone' } }),
    comment(9, `Quoted summary:\n${summary.body}`),
  ]) assert.equal(collect([failure, invalid])[0].end, null);
});

test('record-backed notices use the episode causes for the entire adopted span', async () => {
  for (const [causes, kind, expected] of [
    [['failure', 'usage-limit'], 'usage-limit', 'unavailable since'],
    [['usage-limit', 'failure'], 'failure', 'unavailable since'],
    [['failure'], 'usage-limit', 'unavailable since'],
    [['usage-limit'], 'failure', 'unavailable since'],
    [['failure'], 'failure', 'unavailable after a transient failure since'],
    [['usage-limit'], 'usage-limit', 'usage-limited since'],
    [['usage-limit', 'unrecognised'], 'unrecognised', 'unavailable since'],
    [undefined, 'usage-limit', 'unavailable since'],
  ]) {
    const episodes = [{ start: t(2), end: null, causes, merged: [], latest: { time: t(3), body: '', url: 'notice' } }];
    const github = { rest: { issues: { listComments() {} } }, paginate: async () => [
      { user: { login: 'sachiniyer' }, body: render(episodes, t(4)), html_url: 'record' },
    ] };
    const notice = await gateNotice({ github, context: { repo: {} }, since: t(3), now: t(4), kind });
    assert.ok(notice.startsWith(`Codex ${expected} ${t(2)}, 2.0h ago`), notice);
    if (expected === 'unavailable since' && causes) {
      const labels = causes.map(c => ({
        failure: 'transient failure', 'usage-limit': 'usage limit', unrecognised: 'unrecognised response',
      })[c]).join(', then ');
      assert.ok(notice.includes(`(${labels})`), notice);
    }
  }
});

test('missing and unreadable records retain local cause and local duration', async () => {
  for (const kind of ['failure', 'usage-limit', 'unrecognised']) {
    for (const paginate of [async () => [], async () => { throw Error('offline'); }]) {
      const github = { rest: { issues: { listComments() {} } }, paginate };
      const notice = await gateNotice({ github, context: { repo: {} }, since: t(3), now: t(4), kind });
      const label = ({
        failure: 'unavailable after a transient failure',
        'usage-limit': 'usage-limited',
        unrecognised: 'unavailable after an unrecognised response',
      })[kind];
      assert.ok(notice.startsWith(`Codex ${label} since ${t(3)}, 1.0h ago`), notice);
    }
  }
});

test('#4052: a Completed row without a review artifact cannot close an episode', () => {
  for (const sha of [head, 'b'.repeat(40)]) {
    const summary = summaryArtifact([summaryRow(3, { commit: sha.slice(0, 7) })]);
    const episodes = aggregate([{ number: 4051, head: { sha: head }, merged_at: t(4),
      artifacts: [comment(2, limits[0]), summary] }], t(5));
    assert.equal(episodes[0].end, null);
    assert.deepEqual(episodes[0].merged, [4051]);
  }
});

test('#4052: superseded rows need matching fresh corroboration and cannot backdate a merge', () => {
  const old = 'b'.repeat(40);
  const summary = summaryArtifact([summaryRow(3, { commit: old.slice(0, 7) })]);
  const review = comment(5, "### 💡 Codex Review\n\nDidn't find any major issues.", { id: 3606, commit_id: old, submitted_at: t(5) });
  const pull = { number: 4051, head: { sha: head }, created_at: t(0), merged_at: t(4),
    commitDates: { [old]: t(1) }, artifacts: [comment(2, limits[0]), summary, review] };
  assert.deepEqual(aggregate([pull], t(6)).map(e => [e.end, e.merged]), [[t(5), [4051]]]);
  for (const invalid of [
    { ...review, commit_id: head },
    { ...review, user: { login: 'someone' } },
    { ...review, created_at: t(1), submitted_at: t(1) },
  ]) assert.equal(aggregate([{ ...pull, artifacts: [pull.artifacts[0], summary, invalid] }], t(6))[0].end, null);
});

test('#4052: live sweep reads commit and paginated push anchors before accepting a row', async () => {
  const summary = summaryArtifact([summaryRow(4, { commit: head.slice(0, 7) })]);
  const review = comment(2, "### 💡 Codex Review\n\nDidn't find any major issues.", { id: 3606, commit_id: head, submitted_at: t(2) });
  let unreadable = false;
  const calls = [];
  const writes = [];
  const api = async (route, options = {}) => {
    calls.push([route, options]);
    if (options.method) { writes.push(options.body); return { body: options.body }; }
    if (route.includes('/issues/3932/comments')) return [];
    if (route.includes('/pulls?')) return [{ number: 4051, head: { sha: head }, created_at: t(0), updated_at: t(5), merged_at: t(5) }];
    if (route.includes('/issues/4051/comments')) return [comment(3, limits[0]), summary];
    if (route.includes('/pulls/4051/reviews')) return [review];
    if (route.includes('/pulls/4051/comments')) return [];
    if (route.includes('/commits/')) return { sha: head, commit: { committer: { date: t(1) } } };
    if (route === 'graphql') {
      if (unreadable) throw Error('push history unavailable');
      const first = !options.variables.cursor;
      return { data: { repository: { pullRequest: { timelineItems: {
        pageInfo: { hasNextPage: first, endCursor: first ? 'next' : null },
        nodes: first ? [] : [{ createdAt: t(3), afterCommit: { oid: head } }],
      } } } } };
    }
    throw Error(route);
  };
  await sweep(api, 'owner/repo', t(6));
  const record = readRecord({ body: writes[0], user: { login: 'sachiniyer' } });
  assert.equal(record.episodes[0].end, null, 'the review predates the force-push');
  assert.deepEqual(record.episodes[0].merged, [4051]);
  assert.equal(calls.filter(([route]) => route === 'graphql').length, 2);
  unreadable = true;
  // The unreadable push history degrades to an incomplete record (#4629):
  // the write still happens, says the scan was partial, and — the fake never
  // serves the record back — carries an empty episode list rather than the
  // partial scan's.
  await sweep(api, 'owner/repo', t(6));
  assert.equal(writes.length, 2);
  assert.match(writes[1], /incomplete/i);
});

test('3954286650: an unrecognised submitted review cannot turn a row into recovery', () => {
  const response = comment(3, environmentMissing, { id: 3606, commit_id: head, submitted_at: t(3) });
  const summary = summaryArtifact([summaryRow(4, { commit: head.slice(0, 7) })]);
  const [episode] = aggregate([{ number: 4053, head: { sha: head }, merged_at: t(5),
    artifacts: [comment(2, limits[0]), response, summary] }], t(6));
  assert.equal(episode.end, null);
  assert.equal(episode.latest.kind, 'unrecognised');
  assert.equal(episode.latest.body, environmentMissing);
  assert.deepEqual(episode.merged, [4053]);
});

test('3954623225: a bare repeat row cannot close an outage using an earlier review', () => {
  for (const sha of [head, 'b'.repeat(40)]) {
    const review = comment(1, "### 💡 Codex Review\n\nDidn't find any major issues.", {
      id: 3606, commit_id: sha, submitted_at: t(1) });
    const summary = summaryArtifact([summaryRow(3, { commit: sha.slice(0, 7) })]);
    const collect = artifacts => aggregate([{ number: 4053, head: { sha: head },
      created_at: t(0), artifacts }], t(5));
    const limit = comment(2, limits[0], { commit_id: sha });
    assert.equal(collect([review, limit, summary])[0].end, null);
    const fresh = { ...review, id: 3954623225, created_at: t(3), submitted_at: t(3) };
    assert.equal(collect([review, limit, summary, fresh])[0].end, t(3));
    assert.deepEqual(collect([review, summary]), []);
  }
});

test('#4078: merges after recovery belong to the latest qualifying notice episode', () => {
  const recovery = { number: 90, head: { sha: head }, artifacts: [verdict(3), verdict(6), verdict(9)] };
  const late = { number: 4051, head: { sha: head }, merged_at: t(10), artifacts: [comment(2, limits[0])] };
  const repeated = { number: 4031, head: { sha: head }, merged_at: t(10),
    artifacts: [comment(8, limits[0]), comment(2, limits[0]), comment(5, limits[0]), comment(11, limits[0])] };
  const inside = { number: 3, head: { sha: head }, merged_at: t(5), artifacts: [comment(5, limits[0])] };
  const covered = { number: 4, head: { sha: head }, merged_at: t(10), artifacts: [comment(2, limits[0]), verdict(1)] };
  const pulls = [recovery, late, repeated, inside, covered];
  const episodes = aggregate(pulls, t(12));
  assert.deepEqual(episodes.map(e => [e.start, e.end, e.merged]), [
    [t(2), t(3), [4051]], [t(5), t(6), [3]], [t(8), t(9), [4031]], [t(11), null, []],
  ]);
  assert.deepEqual(episodes.flatMap(e => e.merged).sort((a, b) => a - b), [3, 4031, 4051]);
  assert.deepEqual(aggregate(pulls.reverse(), t(12)), episodes);
});

test('#4078: a merge after the freeze boundary is attributed once to its retained episode', async () => {
  const frozen = aggregate([{ number: 1, head: { sha: head },
    artifacts: [comment(2, limits[0]), verdict(3, 'b'.repeat(40))] }], t(4))[0];
  const now = tomorrow(8);
  const pulls = [{ number: 1, updated_at: tomorrow(7), merged_at: tomorrow(6), head: { sha: head } }];
  const artifactsByRoute = { '/issues/1/comments': [comment(2, limits[0]), verdict(3, 'b'.repeat(40))] };
  const first = await runRecordedSweep({ episodes: [frozen], pulls, artifactsByRoute, now });
  assert.deepEqual(first.episodes, [{ ...frozen, merged: [1] }]);
  const repeat = await runRecordedSweep({ episodes: first.episodes, pulls, artifactsByRoute, now });
  assert.deepEqual(repeat.episodes, first.episodes);
  const newer = await runRecordedSweep({ episodes: first.episodes, pulls,
    artifactsByRoute: { '/issues/1/comments': [...artifactsByRoute['/issues/1/comments'],
      comment(4, limits[0], { created_at: tomorrow(4) })] }, now });
  assert.deepEqual(newer.episodes.map(e => [e.start, e.merged]), [[t(2), []], [tomorrow(4), [1]]]);
});

// #4241: the count must accept the same head names the gate accepted at merge
// time. #4233's shape — Codex reviewed the only content commit hours before the
// outage, and the merged head was a clean update-branch merge of it with
// master. Recorded as degraded before this fix; a real review, not an escape.
test('a verdict bound to a proven content head covers the merged head', () => {
  const CONTENT = '8d6fa799576f23afdc5ca227c91834000a2729c0';
  const LAP = '9e27c60100000000000000000000000000000000';
  const MERGE = '506829439dcdd89713b7544f7a7bb453f7c78ac9';
  const contentHead = { oid: CONTENT, committedDate: t(1), evidenceHeadOids: [LAP, CONTENT] };
  const pull = (extra = {}, artifacts = [comment(3, limits[0]), verdict(1, CONTENT)]) =>
    ({ number: 4233, head: { sha: MERGE }, merged_at: t(5), artifacts, ...extra });

  // Without the proof nothing changed: the head-only rule still counts it.
  assert.deepEqual(aggregate([pull()], t(6))[0].merged, [4233]);
  // With it, the verdict on the terminal content head covers the merge.
  assert.deepEqual(aggregate([pull({ contentHead })], t(6))[0].merged, []);
  // A verdict on a tree-proven intermediate head covers it too (#4239's set).
  assert.deepEqual(aggregate([pull({ contentHead }, [comment(3, limits[0]), verdict(1, LAP)])], t(6))[0].merged, []);
  // A verdict naming an unrelated commit still leaves the merge degraded.
  assert.deepEqual(aggregate([pull({ contentHead }, [comment(3, limits[0]), verdict(1, 'b'.repeat(40))])], t(6))[0].merged, [4233]);
});

// The same pin through the live sweep: the api fake serves the commit, compare
// and tree reads updateBranchContentHead makes, so the counted set is the one
// the gate's proof produced — not a restated copy.
test('the sweep proves the content head before counting a merge degraded', async () => {
  const CONTENT = '8d6fa799576f23afdc5ca227c91834000a2729c0';
  const MERGE = '506829439dcdd89713b7544f7a7bb453f7c78ac9';
  const BASE = '9ac0ffee00000000000000000000000000000000';
  const MERGE_BASE = 'ba5eba5e00000000000000000000000000000000';
  const PARENT = 'aaaa000000000000000000000000000000000000';
  const commits = {
    [MERGE]: { date: t(5), parents: [CONTENT, BASE] },
    [CONTENT]: { date: t(1), parents: [PARENT] },
    [BASE]: { date: t(4), parents: [MERGE_BASE] },
    [MERGE_BASE]: { date: t(0), parents: [] },
    [PARENT]: { date: t(0), parents: [] },
  };
  const byRef = (ref) => {
    const sha = Object.keys(commits).find(candidate => candidate.startsWith(ref));
    const entry = sha && commits[sha];
    return entry && { sha, commit: { committer: { date: entry.date }, tree: { sha } },
      parents: entry.parents.map(parent => ({ sha: parent })) };
  };
  for (const contained of [true, false]) {
    const writes = [];
    const calls = [];
    const api = async (route, options = {}) => {
      calls.push(route);
      if (options.method) { writes.push(options.body); return { body: options.body }; }
      if (route.includes('/issues/3932/comments')) return [];
      if (route.includes('/pulls?')) return [{ number: 4233, created_at: t(0), updated_at: t(5),
        merged_at: t(5), head: { sha: MERGE }, base: { ref: 'master' } }];
      if (route.includes('/issues/4233/comments')) return [verdict(2, CONTENT), comment(3, limits[0])];
      if (route.includes('/pulls/4233/comments') || route.includes('/pulls/4233/reviews')) return [];
      if (route.includes('/compare/')) return {
        status: contained ? 'behind' : 'diverged', merge_base_commit: { sha: MERGE_BASE } };
      if (route.includes('/git/trees/')) return {
        sha: route.split('/git/trees/')[1].split('?')[0], truncated: false, tree: [] };
      if (route.includes('/commits/')) {
        const commit = byRef(route.split('/commits/')[1].split('?')[0]);
        if (!commit) throw new Error(`unknown commit ${route}`);
        return commit;
      }
      throw new Error(route);
    };
    await sweep(api, 'owner/repo', t(6));
    const record = readRecord({ body: writes[0], user: { login: 'sachiniyer' } });
    if (contained) {
      assert.deepEqual(record.episodes[0].merged, [],
        'a verdict bound to the proven content head covers the merged head');
      assert.match(writes[0], /Degraded merges: 0/);
      assert.ok(calls.some(route => route.includes('/compare/master...')),
        'the update-branch proof ran rather than being bypassed');
    } else {
      assert.deepEqual(record.episodes[0].merged, [4233],
        'a merge the proof does not accept keeps the head-only count');
    }
  }
});

// #4629: the live sweep drives `gh api` through an execFileSync helper, and
// one transient failure inside the multi-hundred-call scan must not kill the
// run. These stub the exec layer itself — a dropped body, a transport
// timeout, a 5xx, a secondary-rate-limit 403, and a sustained outage.
function ghFailure(stderr, { status = 1 } = {}) {
  const error = new Error(`Command failed: gh api\n${stderr}`);
  error.status = status;
  error.stderr = stderr;
  return error;
}

// Replays gh's wire format: paginated endpoints emit each page as one JSON
// array line (`--jq '@json'`), single reads and writes a single document.
// `handler` answers by route (and sees argv, so it can fail a write) and may
// throw a process error or return a raw body string.
function fakeGh(handler) {
  const calls = [];
  const writes = [];
  const execFileSync = (command, args, { input } = {}) => {
    calls.push(args);
    assert.equal(command, 'gh');
    const answer = handler(args[1], args, input);
    if (typeof answer === 'string') return answer;
    if (args.includes('--method')) {
      writes.push(JSON.parse(input).body);
      return JSON.stringify({ id: 42, html_url: 'https://example.com/record' });
    }
    return JSON.stringify(answer);
  };
  return { calls, writes, execFileSync };
}
const callCount = (calls, part) => calls.filter(args => String(args[1]).includes(part)).length;
const writeCount = (calls) => calls.filter(args => args.includes('--method')).length;
const outageScanFixture = (route, args = []) => {
  if (args.includes('--method')) return { id: 42, html_url: 'https://example.com/record' };
  if (route.includes('/issues/3932/comments')) return [];
  if (route.includes('/pulls?')) return [{ number: 2, created_at: t(0), updated_at: t(9), merged_at: t(8), head: { sha: head } }];
  if (route.includes('/issues/2/comments')) return [comment(2, limits[1])];
  if (route.includes('/pulls/2/comments') || route.includes('/pulls/2/reviews')) return [];
  throw new Error(`unstubbed route ${route}`);
};

test('#4629: transient gh api failures retry and the sweep completes', async () => {
  for (const [name, part, fail] of [
    ['an empty body', '/pulls?', () => ''],
    ['a truncated page line', '/pulls/2/comments', () => '[{"number":2,"updated_at"'],
    ['an empty page envelope', '/pulls/2/comments', () => ''],
    ['a non-collection page', '/pulls/2/comments', () => '{"message":"Server Error"}'],
    ['a transport timeout', '/pulls/2/reviews', () => {
      throw ghFailure('Get "https://api.github.com/x": dial tcp 140.82.113.6:443: i/o timeout');
    }],
    ['a 5xx', '/pulls?', () => { throw ghFailure('gh: Server Error (HTTP 502)'); }],
    ['a secondary rate limit', '/issues/2/comments', () => {
      throw ghFailure('gh: You have exceeded a secondary rate limit. (HTTP 403)');
    }],
  ]) {
    let failing = true;
    const { calls, writes, execFileSync } = fakeGh((route, args) => {
      if (failing && route.includes(part)) { failing = false; return fail(); }
      return outageScanFixture(route, args);
    });
    const api = createGhApi({ execFileSync, sleep: async () => {}, delays: [0, 0, 0], log: () => {} });
    await sweep(api, 'owner/repo', t(10));
    assert.equal(callCount(calls, part), 2, `${name}: the failed call must be retried`);
    assert.equal(writes.length, 1, name);
    assert.match(writes[0], /unavailable since 2026-09-05T02/, name);
    assert.doesNotMatch(writes[0], /incomplete/i, name);
  }
});

test('#4629: a gh failure that outlives its retries writes an incomplete record', async () => {
  const previous = { start: t(2), end: null, merged: [2], causes: ['usage-limit'],
    latest: { time: t(2), url: 'https://example.com/2', body: limits[1], kind: 'usage-limit' } };
  const existing = { id: 42, user: { login: 'sachiniyer' }, body: render([previous], t(5)) };
  const { calls, writes, execFileSync } = fakeGh((route, args) => {
    if (route.includes('/issues/3932/comments')) return [existing];
    if (route.includes('/pulls?')) throw ghFailure('Get "https://api.github.com/x": dial tcp: i/o timeout');
    return outageScanFixture(route, args);
  });
  const api = createGhApi({ execFileSync, sleep: async () => {}, delays: [0, 0, 0], log: () => {} });
  await sweep(api, 'owner/repo', t(10));
  assert.equal(callCount(calls, '/pulls?'), 4, 'the read is retried on a bounded schedule then stops');
  assert.equal(writes.length, 1, 'a scan that cannot finish still writes — the record marks itself incomplete');
  assert.match(writes[0], /incomplete/i);
  assert.match(writes[0], /Status: unavailable as of 2026-09-05T05:00:00\.000Z \(last complete observation\)/);
  assert.doesNotMatch(writes[0], /Status: unavailable\./);
  const record = readRecord({ body: writes[0], user: { login: 'sachiniyer' } });
  assert.deepEqual(record.episodes, [previous],
    'an incomplete scan keeps the last complete episodes rather than restating them from partial data');
  assert.equal(record.observedAt, t(5), 'observedAt stays at the last complete sweep');
  assert.ok(record.incomplete?.at, 'the record marks the scan incomplete');
});

test('#4629: a real 4xx answer is not retried, and still degrades to a marked record', async () => {
  for (const stderr of [
    'gh: Not Found (HTTP 404)',
    'gh: Validation Failed (HTTP 422)',
    'gh: Forbidden. This integration is not allowed to read that. (HTTP 403)',
  ]) {
    const { calls, writes, execFileSync } = fakeGh((route, args) => {
      if (route.includes('/pulls/2/comments')) throw ghFailure(stderr);
      return outageScanFixture(route, args);
    });
    const api = createGhApi({ execFileSync, sleep: async () => {}, delays: [0, 0, 0], log: () => {} });
    await sweep(api, 'owner/repo', t(10));
    assert.equal(callCount(calls, '/pulls/2/comments'), 1, `a 4xx verdict is not retried: ${stderr}`);
    assert.equal(writes.length, 1);
    assert.match(writes[0], /incomplete/i);
  }
});

// #7605: the read tonight's incident lost is the /commits/ read behind a
// Completed summary row — one lazy-generation 422 degraded the whole sweep.
// This fixture puts a commit into the scan's commit set so /commits/ runs.
const commitRowFixture = (route, args = []) => {
  if (args.includes('--method')) return { id: 42, html_url: 'https://example.com/record' };
  if (route === 'graphql') return { data: { repository: { pullRequest: { timelineItems: {
    pageInfo: { hasNextPage: false, endCursor: null }, nodes: [] } } } } };
  if (route.includes('/issues/3932/comments')) return [];
  if (route.includes('/pulls?')) return [{ number: 6544, created_at: t(0), updated_at: t(9),
    merged_at: t(8), head: { sha: head } }];
  if (route.includes('/issues/6544/comments')) return [comment(2, limits[1]),
    summaryArtifact([summaryRow(4, { commit: head.slice(0, 7) })])];
  if (route.includes('/pulls/6544/reviews')) return [comment(3,
    "### 💡 Codex Review\n\nDidn't find any major issues.",
    { id: 3606, commit_id: head, submitted_at: t(3) })];
  if (route.includes('/pulls/6544/comments')) return [];
  if (route.includes('/commits/')) return { sha: head, commit: { committer: { date: t(1) } } };
  throw new Error(`unstubbed route ${route}`);
};

test('#7605: GitHub\'s lazy-generation 422 retries on the transport schedule; other 422s stay verdicts', async () => {
  for (const [name, stderr, failures, attempts, bodyMatch] of [
    // The incident's shape: one 422, then an answer — the sweep completes.
    ['a generation 422 that answers on retry',
      'gh: The request is taking too long to generate. (HTTP 422)', 1, 2, /availability — recovered/],
    // A 422 naming no transient cause stays a verdict — no retry, and the
    // record still marks itself incomplete rather than posing as a clean read.
    ['a validation 422', 'gh: Validation Failed (HTTP 422)', Infinity, 1, /incomplete/i],
    // A generation 422 that outlives its bounded retries degrades the same way.
    ['a generation 422 that outlives its retries',
      'gh: The request is taking too long to generate. (HTTP 422)', Infinity, 4, /incomplete/i],
  ]) {
    let failing = failures;
    const { calls, writes, execFileSync } = fakeGh((route, args) => {
      if (failing && route.includes('/commits/')) { failing -= 1; throw ghFailure(stderr); }
      return commitRowFixture(route, args);
    });
    const sleeps = [];
    const api = createGhApi({ execFileSync, sleep: async ms => { sleeps.push(ms); },
      delays: [0, 0, 0], log: () => {} });
    await sweep(api, 'owner/repo', t(10));
    assert.equal(callCount(calls, '/commits/'), attempts, name);
    assert.equal(writes.length, 1, name);
    assert.match(writes[0], bodyMatch, name);
    assert.deepEqual(sleeps, Array(attempts - 1).fill(0),
      `${name}: retries take the transport schedule, not the ≥60s rate-limit floor`);
  }
});

test('#8138: the scan budget charges every request gh makes — retries and pages, not just calls', async () => {
  // Codex review repro: through the real createGhApi wrapper, a transient
  // failure's retry and a second --paginate page each spend quota, so they
  // must spend budget too. Counted per call this run fits a 5-call budget
  // (list + three reads) and claims completion; counted per request it has
  // spent all five before the reviews read, so it stops honestly instead.
  let failed = false;
  const { calls, writes, execFileSync } = fakeGh((route, args) => {
    if (route.includes('/pulls/2/comments')) return `${JSON.stringify([])}\n${JSON.stringify([])}`;
    if (route.includes('/issues/2/comments') && !failed) {
      failed = true;
      throw ghFailure('gh: Server Error (HTTP 502)');
    }
    return withRecord(outageScanFixture)(route, args);
  });
  const api = createGhApi({ execFileSync, sleep: async () => {}, log: () => {} });
  await sweep(api, 'owner/repo', t(10), { scanBudget: 5 });
  assert.equal(callCount(calls, '/issues/2/comments'), 2, 'the retried read ran twice');
  assert.equal(callCount(calls, '/pulls/2/reviews'), 0, 'no read starts once the budget is spent');
  const state = readRecord({ body: writes.at(-1), user: { login: 'sachiniyer' } });
  assert.match(state.incomplete?.reason || '', /budget/, 'the run says it stopped at the budget');
});

test('#4629: a record-create POST replays only a rate-limit refusal, never an ambiguous failure', async () => {
  for (const [name, failPost, attempts, matches] of [
    ['a 5xx answer', () => { throw ghFailure('gh: Server Error (HTTP 502)'); }, 1, /502/],
    ['a transport failure', () => { throw ghFailure('Post "https://api.github.com/x": EOF'); }, 1, /EOF/],
    // The POST may have committed; an unreadable response cannot tell us.
    ['an unreadable response body', () => '{"id":42', 1, /JSON|end of JSON/],
    // A rate-limit refusal is a definitive "nothing was created" — replayable.
    ['a rate-limit refusal', () => {
      throw ghFailure('gh: You have exceeded a secondary rate limit. (HTTP 403)');
    }, 2, /unavailable since/],
  ]) {
    let failing = true;
    const { calls, writes, execFileSync } = fakeGh((route, args) => {
      if (failing && args.includes('--method')) { failing = false; return failPost(); }
      return outageScanFixture(route, args);
    });
    const api = createGhApi({ execFileSync, sleep: async () => {}, delays: [0, 0, 0], log: () => {} });
    if (attempts === 1) {
      await assert.rejects(sweep(api, 'owner/repo', t(10)), matches, name);
    } else {
      await sweep(api, 'owner/repo', t(10));
      assert.match(writes[0], matches, name);
    }
    assert.equal(writeCount(calls), attempts,
      `${name}: an ambiguous create is never replayed — a duplicate record breaks every later sweep`);
  }
});

test('#4629: an unreadable policy-record read retries, then fails without a blind duplicate POST', async () => {
  const { calls, writes, execFileSync } = fakeGh((route, args) => {
    if (route.includes('/issues/3932/comments') && !args.includes('--method')) return '';
    return outageScanFixture(route, args);
  });
  const api = createGhApi({ execFileSync, sleep: async () => {}, delays: [0, 0, 0], log: () => {} });
  await assert.rejects(sweep(api, 'owner/repo', t(10)), /no output/);
  assert.equal(callCount(calls, '/issues/3932/comments'), 4, 'the bootstrap read still exhausts its retries');
  assert.equal(writes.length, 0, 'no record may be created while the existing one is unreadable');
});

test('#4629: an incomplete record never claims a still-running outage across the unobserved gap', async () => {
  const episodes = [{ start: t(2), end: null, merged: [2], causes: ['usage-limit'],
    latest: { time: t(2), url: 'https://example.com/2', body: limits[1], kind: 'usage-limit' } }];
  const body = render(episodes, t(9), { at: t(9), reason: 'dial tcp: i/o timeout', observedAt: t(5) });
  assert.match(body, /availability — unknown \(sweep incomplete\)/);
  assert.match(body, /3\.0h elapsed/, 'elapsed time stops at the last complete observation');
  assert.match(body, /Status: unavailable as of 2026-09-05T05/, 'the open episode is labelled a last observation, not current');
  assert.doesNotMatch(body, /7\.0h/, 'must not stretch a stale outage across the unobserved gap');
  const github = { rest: { issues: { listComments() {} } }, paginate: async () => [
    { user: { login: 'sachiniyer' }, body, html_url: 'https://example.com/record' },
  ] };
  // The gate falls back to the duration this PR observed itself rather than
  // adopting the stale active episode's start.
  const notice = await gateNotice({ github, context: { repo: {} }, since: t(8), now: t(12), kind: 'usage-limit' });
  assert.ok(notice.startsWith(`Codex usage-limited since ${t(8)}, 4.0h ago`), notice);
  assert.match(notice, /sweep incomplete/);
});

test('#4629: a rate-limit refusal waits at least GitHub\'s documented minimum between retries', async () => {
  for (const stderr of [
    'gh: You have exceeded a secondary rate limit. (HTTP 403)',
    // GraphQL secondary limits can return HTTP 200 — gh exits nonzero on the
    // errors payload with no `HTTP nnn` for ghHttpStatus to read.
    'gh: You have exceeded a secondary rate limit. Please wait a few minutes before you try again.',
  ]) {
    let failures = 2;
    const sleeps = [];
    const { execFileSync } = fakeGh((route, args) => {
      if (failures && route.includes('/pulls/2/reviews')) {
        failures -= 1;
        throw ghFailure(stderr);
      }
      return outageScanFixture(route, args);
    });
    const api = createGhApi({ execFileSync, sleep: async ms => { sleeps.push(ms); }, delays: [0, 0, 0], log: () => {} });
    await sweep(api, 'owner/repo', t(10));
    assert.deepEqual(sleeps, [60000, 60000],
      `secondary-limit retries take the documented ≥60s floor, not the transport schedule: ${stderr}`);
  }
});

// #5776: a stacked PR's recorded base branch is deleted when the stack
// collapses, so the gate's compare 404s. That one PR is unprovable; the sweep
// completes. A 5xx (or a 404 with the base ref still present) still aborts.
test('#5776: a deleted stacked base branch does not abort the sweep', async () => {
  const MERGE = '0bc834a39427bd57adc64e4c3c6d0bc8bea55c11';
  const BASE = '9ac0ffee00000000000000000000000000000000';
  const PARENT = 'aaaa000000000000000000000000000000000000';
  const run = async ({ compare, ref }) => {
    const writes = [];
    const api = async (route, options = {}) => {
      if (options.method) { writes.push(options.body); return { body: options.body }; }
      if (route.includes('/issues/3932/comments')) return [];
      if (route.includes('/pulls?')) return [{ number: 5454, created_at: t(0), updated_at: t(5),
        merged_at: t(5), head: { sha: MERGE }, base: { ref: 'matt/project-colors' } }];
      if (route.includes('/issues/5454/comments')) return [comment(3, limits[0])];
      if (route.includes('/pulls/5454/comments') || route.includes('/pulls/5454/reviews')) return [];
      if (route.includes('/compare/')) return compare();
      if (route.includes('/git/ref/heads/')) return ref();
      if (route.includes(`/commits/${MERGE}`)) return { sha: MERGE, parents: [{ sha: PARENT }, { sha: BASE }],
        commit: { committer: { date: t(5) } } };
      throw new Error(route);
    };
    const logs = [];
    const orig = console.error;
    console.error = (m) => logs.push(m);
    try { await sweep(api, 'owner/repo', t(6)); } finally { console.error = orig; }
    return { body: writes[0], logs };
  };
  const notFound = () => { throw ghFailure('gh: Not Found (HTTP 404)'); };

  // Base ref gone: complete record, the PR counted on its merged head only.
  const done = await run({ compare: notFound, ref: notFound });
  assert.doesNotMatch(done.body, /sweep incomplete/);
  assert.match(done.body, /Degraded merges: 1 \(#5454\)/);
  assert.ok(done.logs.some(l => /#5454 content head unprovable.*project-colors/.test(l)));

  // 5xx on the compare: still fails the sweep closed.
  const flake = await run({ compare: () => { throw ghFailure('gh: Server Error (HTTP 502)'); }, ref: notFound });
  assert.match(flake.body, /sweep incomplete/);

  // A 404 while the base ref still exists is not "deleted base": fail closed.
  const present = await run({ compare: notFound, ref: () => ({ ref: 'refs/heads/matt/project-colors' }) });
  assert.match(present.body, /sweep incomplete/);

  // The confirming ref read failing for any reason but 404 also fails closed.
  const authFail = await run({ compare: notFound, ref: () => { throw ghFailure('gh: Bad credentials (HTTP 401)'); } });
  assert.match(authFail.body, /sweep incomplete/);
});

// #7967: the incident that filed it. Four primary rate-limit rejections a
// minute apart, then the sweep gave up — six minutes before the core quota
// reset, a horizon `gh api rate_limit` publishes without spending core quota.
// The give-up path now probes for that reset and names it in the incomplete
// record; injected execFileSync and sleep run the scenario with no real
// network or sleeping.
const RATE_LIMIT_403 = 'gh: API rate limit exceeded for user ID 38194905 (HTTP 403)';

// gh's real message shape: `Command failed: gh api <route> --paginate
// --jq @json` plus a multi-line stderr carrying a request ID — over 300
// characters, so the sweep's 300-char reason slice would eat a reset appended
// to the message.
const realRateLimit403 = (route) => {
  const stderr = 'gh: API rate limit exceeded for user ID 38194905. If you reach out to GitHub Support for help, ' +
    'please include the request ID E5FD:1A2B3C:4D5E6F:789ABC:692A1B2C and the timestamp 2026-11-29T04:29:23Z. (HTTP 403)';
  return Object.assign(new Error(`Command failed: gh api ${route} --paginate --jq @json\n${stderr}`),
    { stderr, status: 1 });
};

// The wall clock is injectable so a wait for the quota reset runs without a
// real sleep: `now` feeds the probe's wait computation, and each recorded
// sleep advances it, so a second probe sees the post-wait instant.
function fakeRateLimitClock(start) {
  let nowMs = Date.parse(start);
  return {
    startMs: nowMs,
    now: () => nowMs,
    advance: (ms) => { nowMs += ms; },
    // The reset the probe reports: a fixed instant `offsetMs` ahead of
    // whenever the give-up path asks, as unix seconds.
    resetEpochAhead: (offsetMs) => Math.floor((nowMs + offsetMs) / 1000),
  };
}

// Wraps a scan fixture so the #3932 record read answers one existing record
// with the node id the pre-wait updateIssueComment write needs. The default
// body predates the scan window: an observedAt older than the fixture PRs'
// updated_at keeps the #8138 cursor from settling them — these tests exercise
// the retry/wait machinery, so every endpoint must actually be called.
const withRecord = (fixture, body) => (route, args = []) =>
  route.includes('/issues/3932/comments') && !args.includes('--method')
    ? [{ id: 42, node_id: 'IC_42', user: { login: 'sachiniyer' },
        body: body || render([], '2026-09-04T00:00:00.000Z') }]
    : fixture(route, args);

// `failing` maps route parts to a rejection count: each matching call throws
// `throwing` (default the incident's rate-limit 403, or gh's real long
// message shape under `realMessage`) that many times before answering. The
// part 'graphql' matches the scan's GraphQL reads (readForcePushes); a
// `write:` prefix narrows a part to method-carrying calls. `transient` maps
// the same way but throws a 502 — the fresh-schedule check needs a retryable
// failure that is not a rate limit. `probeFor(clock)` answers
// `gh api rate_limit` when the give-up path probes; it may return the status
// object, a raw body string, or throw. `graphql.writeThrows` fails the
// pre-wait durability write (a --input graphql call) to veto the wait.
// `advanceClock` false keeps the wall clock still across sleeps: the probe
// then reports the same reset instant twice, which is how the once-per-reset
// wait guard is exercised rather than the waitMs<=0 path. `jitter` and
// `sleepBudgetMs` reach createGhApi's wait jitter and shared sleep budget;
// the harness defaults jitter to zero so sleeps stay deterministic.
// `allowThrow` returns the sweep's rejection under `threw` instead of
// raising it — a final write that gives up propagates out of sweep().
// The fake is honest about the graphql pool: when the probe last answered
// `graphql.remaining: 0`, a graphql mutation is refused exactly as GitHub
// would refuse it — a durability write on the exhausted pool cannot pass.
async function runRateLimitedSweep({ probeFor, failing = {}, transient = {},
  fixture = outageScanFixture, graphql = {}, throwing, realMessage, advanceClock = true,
  jitter = () => 0, sleepBudgetMs, clockAdvanceOn, allowThrow }) {
  const clock = fakeRateLimitClock('2026-11-29T04:26:00.000Z');
  const budget = sleepBudgetMs ?? 900000;
  const sleeps = [];
  let probes = 0;
  let lastProbe;
  let bumped = !clockAdvanceOn;
  const left = new Map(Object.entries(failing));
  const tleft = new Map(Object.entries(transient));
  const graphqlWrites = [];
  // Every write call in order: the pre-wait durability write (graphql --input
  // or REST --method PATCH) and the final record write.
  const writeCalls = [];
  const { calls, writes, execFileSync } = fakeGh((route, args, input) => {
    // Simulates a scan that consumed real wall time — the one-time bump makes
    // the first matching route cost clockAdvanceOn.ms of clock.
    if (!bumped && route.includes(clockAdvanceOn.part)) {
      bumped = true;
      clock.advance(clockAdvanceOn.ms);
    }
    if (route === 'rate_limit') {
      probes += 1;
      const answer = probeFor(clock);
      lastProbe = typeof answer === 'object' && answer !== null ? answer : undefined;
      return answer;
    }
    if (route === 'graphql') {
      // The pre-wait durability write rides stdin as {query, variables}; the
      // scan's own graphql calls carry `-f query=` in argv instead.
      if (args.includes('--input')) {
        const payload = JSON.parse(input);
        graphqlWrites.push(payload.variables?.body);
        writeCalls.push({ index: calls.length - 1, kind: 'graphql', method: 'MUTATION',
          id: payload.variables?.id, body: payload.variables?.body });
        if (lastProbe?.resources?.graphql?.remaining === 0) {
          throw ghFailure('gh: API rate limit exceeded for user ID 38194905 (HTTP 403)');
        }
        if (graphql.writeThrows) throw ghFailure(graphql.writeThrows);
        assert.match(payload.query, /updateIssueComment/, 'the only graphql write is the durable record update');
        assert.equal(payload.variables?.id, 'IC_42', 'the write targets the existing record by node id');
        return { data: { updateIssueComment: { clientMutationId: null } } };
      }
      if (left.get('graphql') > 0) {
        left.set('graphql', left.get('graphql') - 1);
        throw throwing || (realMessage ? realRateLimit403(route) : ghFailure(RATE_LIMIT_403));
      }
      return { data: { repository: { pullRequest: { timelineItems: {
        pageInfo: { hasNextPage: false, endCursor: null }, nodes: [] } } } } };
    }
    if (args.includes('--method')) {
      writeCalls.push({ index: calls.length - 1, kind: 'rest',
        method: args[args.indexOf('--method') + 1], route, body: JSON.parse(input).body });
    }
    const part = [...left.keys()].find(key => {
      const writeOnly = key.startsWith('write:');
      return route.includes(writeOnly ? key.slice(6) : key) &&
        (!writeOnly || args.includes('--method'));
    });
    if (part && left.get(part) > 0) {
      left.set(part, left.get(part) - 1);
      throw throwing || (realMessage ? realRateLimit403(route) : ghFailure(RATE_LIMIT_403));
    }
    const tpart = [...tleft.keys()].find(key => route.includes(key));
    if (tpart && tleft.get(tpart) > 0) {
      tleft.set(tpart, tleft.get(tpart) - 1);
      throw ghFailure('gh: Server Error (HTTP 502)');
    }
    return fixture(route, args);
  });
  // No delays override: the recorded sleep sequence is master's own schedule —
  // rate-limit floors dominate the [2s, 8s, 30s] retries.
  const api = createGhApi({ execFileSync,
    sleep: async ms => { sleeps.push(ms); if (advanceClock) clock.advance(ms); },
    now: clock.now, jitter, ...(sleepBudgetMs !== undefined ? { sleepBudgetMs } : {}), log: () => {} });
  let threw = null;
  try {
    await sweep(api, 'owner/repo', t(10));
  } catch (error) {
    if (!allowThrow) throw error;
    threw = error;
  }
  return { calls, writes, sleeps, probes, graphqlWrites, writeCalls, clock, budget, threw };
}
// Index of the pre-wait durability write in the recorded calls: the only
// graphql call that carries its payload on stdin.
const preWriteIndex = (calls) => calls.findIndex(args =>
  args[1] === 'graphql' && args.includes('--input'));
const lastCallIndex = (calls, part) => calls
  .map((args, i) => String(args[1]).includes(part) ? i : -1).filter(i => i >= 0).at(-1);
const incompleteRecordOf = (body) => readRecord({ body, user: { login: 'sachiniyer' } }).incomplete;

test('#7967: a rate-limit give-up names the core quota reset — the incident\'s shape and message', async () => {
  const resetIso = '2026-11-29T04:35:22.000Z';
  const { calls, writes, sleeps, probes } = await runRateLimitedSweep({
    realMessage: true,
    failing: { '/pulls/2/reviews': 4 },
    probeFor: () => ({ resources: { core: { remaining: 0, reset: Date.parse(resetIso) / 1000 } } }),
  });
  assert.equal(callCount(calls, '/pulls/2/reviews'), 4,
    'four rejections, then the give-up — exactly master\'s retry count');
  assert.equal(probes, 1, 'the quota probe runs once, at the give-up point');
  assert.deepEqual(sleeps, [60000, 60000, 60000],
    'the sleep sequence is master\'s rate-limit schedule and nothing else — no extra sleep anywhere');
  assert.equal(writeCount(calls), 1, 'exactly one #3932 write');
  assert.match(writes[0], /incomplete/i);
  const incomplete = incompleteRecordOf(writes[0]);
  assert.equal(incomplete.quotaResetAt, resetIso,
    'the reset travels its own field — the 300-char reason slice cannot truncate it away');
  assert.equal(incomplete.quotaResetPool, 'core', 'the exhausted pool travels with it');
  assert.match(writes[0], /The core quota resets at/, 'the human-readable record names the pool');
  assert.ok(writes[0].includes(resetIso), 'the human-readable record names the reset');
  assert.ok(incomplete.reason.length <= 300);
});

test('#7967: an unreadable or unusable probe answer leaves the error exactly as master rethrows it', async () => {
  for (const [name, probeFor] of [
    ['a probe that fails', () => { throw ghFailure('gh: Forbidden (HTTP 403)'); }],
    ['a probe answer that is not JSON', () => 'not json'],
    ['an out-of-range reset', () => ({ resources: { core: { remaining: 0, reset: 1e13 } } })],
    ['a null reset', () => ({ resources: { core: { remaining: 0, reset: null } } })],
  ]) {
    // Run both without a record and with one: only the second exercises the
    // wait arm itself — without an existing record the absent-record veto
    // alone blocks any wait, so a mutant that waited after a failed probe
    // could hide behind it.
    for (const [label, fixture] of [
      ['with no record', outageScanFixture],
      ['with an existing record', withRecord(outageScanFixture)],
    ]) {
      const { calls, writes, sleeps, probes, writeCalls } = await runRateLimitedSweep({
        failing: { '/pulls/2/reviews': 4 }, probeFor, fixture });
      assert.equal(probes, 1, `${name} ${label}: the probe still runs at the give-up point`);
      assert.deepEqual(sleeps, [60000, 60000, 60000],
        `${name} ${label}: master's bounded retries run unchanged and stop`);
      assert.equal(writeCalls.length, 1,
        `${name} ${label}: only the give-up write — no durability write, so no wait was taken`);
      assert.match(writes[0], /incomplete/i, `${name} ${label}`);
      assert.match(writes[0], /rate limit/i,
        `${name} ${label}: the original rate-limit reason survives untouched`);
      assert.doesNotMatch(writes[0], /Invalid time value/, `${name} ${label}`);
      assert.equal(incompleteRecordOf(writes[0]).quotaResetAt, undefined,
        `${name} ${label}: nothing is named that could not be read`);
    }
  }
});

test('#7967: core quota remaining means a secondary limit — today\'s schedule, no annotation', async () => {
  const { calls, writes, sleeps, probes } = await runRateLimitedSweep({
    failing: { '/pulls/2/reviews': 4 },
    probeFor: () => ({ resources: { core: { remaining: 3821, reset: 1764000000 } } }),
  });
  assert.equal(probes, 1);
  assert.deepEqual(sleeps, [60000, 60000, 60000],
    'a secondary/abuse limit publishes no usable reset — the bounded retries run and stop');
  assert.equal(writeCount(calls), 1, 'exactly one #3932 write');
  assert.match(writes[0], /incomplete/i);
  assert.equal(incompleteRecordOf(writes[0]).quotaResetAt, undefined,
    'no core exhaustion was observed to name');
});

test('#7967: non-rate-limit failures never run the quota probe', async () => {
  for (const [name, throwing, expectedSleeps] of [
    ['an immediate verdict failure', ghFailure('gh: Bad credentials (HTTP 401)'), []],
    ['a retryable 5xx that outlives its retries',
      ghFailure('gh: HTTP 500 Internal Server Error (HTTP 500)'), [2000, 8000, 30000]],
  ]) {
    const { calls, writes, sleeps, probes } = await runRateLimitedSweep({
      failing: { '/pulls/2/reviews': 4 }, throwing,
      probeFor: () => { throw new Error('the probe must not run'); },
    });
    assert.equal(probes, 0, `${name}: the give-up path probes only rate-limit refusals`);
    assert.deepEqual(sleeps, expectedSleeps, `${name}: master's schedule for this failure class`);
    assert.equal(writeCount(calls), 1, `${name}: exactly one #3932 write`);
    assert.match(writes[0], /incomplete/i, name);
  }
});

// #7967, the wait half: a primary exhaustion with a reset inside the bound is
// waited out rather than degrading the run — but only after this run's
// incomplete record is durable, because the invoker (Master Health Watch's
// hourly af task running the helper in an agent shell) may not outlive the
// wait. The injected clock runs every scenario with no real network or sleep.

test('#7967: a core reset inside the bound is waited out — the incident\'s shape completes', async () => {
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { '/pulls/2/reviews': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(callCount(calls, '/pulls/2/reviews'), 5,
    'four rejections on today\'s schedule, then the waited retry answers');
  assert.equal(probes, 1, 'the quota probe runs once, at the give-up point');
  // Before the wait, this run's incomplete record is written — an
  // updateIssueComment on the record's node id, carried on stdin.
  const preWrite = preWriteIndex(calls);
  assert.ok(preWrite >= 0 && preWrite < lastCallIndex(calls, '/pulls/2/reviews'),
    'the incomplete record is durable before the waited retry');
  assert.equal(graphqlWrites.length, 1);
  assert.match(graphqlWrites[0], /sweep incomplete/);
  assert.ok(graphqlWrites[0].includes('2026-11-29T04:35:00.000Z'),
    'the pre-wait record names the reset it is about to wait out');
  assert.deepEqual(sleeps, [60000, 60000, 60000, 370000],
    'the three 60s retries, then a wait for the reset plus the 10s margin');
  assert.equal(writes.length, 1, 'exactly one final #3932 write');
  assert.doesNotMatch(writes[0], /incomplete/i);
  assert.match(writes[0], /unavailable since 2026-09-05T02/);
});

test('#7967: a reset past the bound gives up exactly as today, naming the reset', async () => {
  const resetIso = '2026-11-29T04:44:10.000Z';
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { '/pulls/2/reviews': 4 },
    probeFor: () => ({ resources: { core: { remaining: 0, reset: Date.parse(resetIso) / 1000 } } }),
  });
  assert.equal(probes, 1);
  assert.equal(callCount(calls, '/pulls/2/reviews'), 4, 'no waited retry happens');
  assert.deepEqual(sleeps, [60000, 60000, 60000],
    'the reset sits inside the shared budget but past the per-wait bound — no wait');
  assert.equal(graphqlWrites.length, 0, 'no durability write is attempted for a wait that never happens');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.ok(writes[0].includes(resetIso), 'the record names the reset it declined to wait for');
});

test('#7967: with no existing record the wait is vetoed — the give-up POST stays the only create', async () => {
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    fixture: outageScanFixture,
    failing: { '/pulls/2/reviews': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(probes, 1);
  assert.equal(graphqlWrites.length, 0,
    'no record exists to make durable, and nothing stale can pose as current — no create branch');
  assert.equal(callCount(calls, 'graphql'), 0,
    'no addComment and no issue-id lookup: at most one create per run and never a blind second');
  assert.equal(callCount(calls, '/pulls/2/reviews'), 4, 'no waited retry happens');
  assert.deepEqual(sleeps, [60000, 60000, 60000], 'today\'s give-up schedule unchanged');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.match(writes[0], /The core quota resets at/);
});

test('#7967: a failed pre-wait write vetoes the wait — today\'s give-up, naming the reset', async () => {
  const resetIso = '2026-11-29T04:35:00.000Z';
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    graphql: { writeThrows: 'gh: Something went wrong while executing your query. (HTTP 502)' },
    failing: { '/pulls/2/reviews': 4 },
    probeFor: () => ({ resources: { core: { remaining: 0, reset: Date.parse(resetIso) / 1000 } } }),
  });
  assert.equal(probes, 1);
  assert.equal(graphqlWrites.length, 1, 'the durability write was attempted');
  assert.equal(callCount(calls, '/pulls/2/reviews'), 4, 'no waited retry happens');
  assert.deepEqual(sleeps, [60000, 60000, 60000],
    'no reset wait is taken when the record could not be made durable first');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.ok(writes[0].includes(resetIso), 'the give-up still names the reset');
});

test('#7967: a re-refused retry after a wait gives up — each reset instant is waited at most once', async () => {
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { '/pulls/2/reviews': 8 },
    advanceClock: false,
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(probes, 2, 'each give-up probes once; the second refusal probes again');
  assert.equal(graphqlWrites.length, 1, 'one durability write for the one wait taken');
  assert.equal(callCount(calls, '/pulls/2/reviews'), 8,
    'the waited retry plus a fresh call\'s bounded retries — then the re-refusal gives up');
  assert.deepEqual(sleeps, [60000, 60000, 60000, 370000, 60000, 60000, 60000],
    'the waited call gets a fresh schedule, and the same reset is never waited twice');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.ok(writes[0].includes('2026-11-29T04:32:00.000Z'), 'the give-up still names the reset');
});

test('#7967: the waited retry gets a fresh call\'s transient-failure schedule', async () => {
  const { calls, writes, sleeps, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { '/pulls/2/reviews': 4 },
    transient: { '/pulls/2/reviews': 1 },
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(callCount(calls, '/pulls/2/reviews'), 6,
    'four rate-limit rejections, the waited retry, one 502, then success');
  assert.equal(graphqlWrites.length, 1);
  assert.deepEqual(sleeps, [60000, 60000, 60000, 370000, 2000],
    'the post-wait transient failure retries on delays[0], not the rate-limit floor or a spent budget');
  assert.equal(writes.length, 1);
  assert.doesNotMatch(writes[0], /incomplete/i);
});

test('#7967: the probe consults the pool the refused call draws from — graphql for a graphql read', async () => {
  const { calls, writes, sleeps, graphqlWrites, writeCalls } = await runRateLimitedSweep({
    fixture: withRecord(commitRowFixture),
    failing: { graphql: 4 },
    probeFor: clock => ({ resources: {
      core: { remaining: 4999, reset: clock.resetEpochAhead(30 * 60000) },
      graphql: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) },
    } }),
  });
  const scanGraphql = calls
    .map((args, i) => args[1] === 'graphql' && !args.includes('--input') ? i : -1)
    .filter(i => i >= 0);
  assert.equal(scanGraphql.length, 5,
    'four refusals on the graphql pool, then the waited retry answers');
  // W2: the durability write cannot draw on the pool the probe just showed
  // exhausted — it is a REST PATCH spending core, and a graphql mutation on
  // the at-0 pool would be refused (the fake models that refusal).
  assert.equal(graphqlWrites.length, 0,
    'no graphql mutation is attempted while the graphql pool is at 0');
  const durable = writeCalls[0];
  assert.equal(durable?.kind, 'rest', 'the pre-wait write is a REST PATCH on the core pool');
  assert.ok(durable.index < scanGraphql.at(-1), 'the record is durable before the waited retry');
  assert.match(durable.body, /sweep incomplete/);
  assert.match(durable.body, /The graphql quota resets at 2026-11-29T04:35:00\.000Z/);
  assert.deepEqual(sleeps, [60000, 60000, 60000, 370000],
    'the wait spans the graphql pool\'s reset — not the core pool\'s, which has quota left');
  assert.equal(writes.length, 2, 'the REST durability write plus the final complete write');
  assert.doesNotMatch(writes[1], /incomplete/i, 'the waited retry lets the scan complete');
});

test('#7967: a graphql refusal with graphql quota remaining keeps today\'s schedule', async () => {
  const { calls, sleeps, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(commitRowFixture),
    failing: { graphql: 4 },
    probeFor: clock => ({ resources: {
      core: { remaining: 4999, reset: clock.resetEpochAhead(30 * 60000) },
      graphql: { remaining: 12, reset: clock.resetEpochAhead(6 * 60000) },
    } }),
  });
  const scanGraphql = calls.filter(args => args[1] === 'graphql' && !args.includes('--input'));
  assert.equal(scanGraphql.length, 4, 'no waited retry happens');
  assert.equal(graphqlWrites.length, 0, 'no durability write: no wait was on the table');
  assert.deepEqual(sleeps, [60000, 60000, 60000],
    'quota remaining on the refused call\'s pool means a secondary limit — bounded retries and stop');
});

test('#7967: the pre-wait write carries the live record on stdin, past the argv limit', async () => {
  // The live record is ~125 KB; `-f body=` cannot carry it past
  // MAX_ARG_STRLEN (131,072), so the updateIssueComment payload rides stdin.
  const episodes = [{ start: t(2), end: null, merged: [2], causes: ['usage-limit'],
    latest: { time: t(2), url: 'https://example.com/2', body: `x${'y'.repeat(140 * 1024)}`, kind: 'usage-limit' } }];
  const recordBody = render(episodes, '2026-11-29T03:00:00.000Z');
  assert.ok(recordBody.length > 131072, 'the fixture record must exceed the argv limit for this test to mean anything');
  const { calls, graphqlWrites, sleeps } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture, recordBody),
    failing: { '/pulls/2/reviews': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  const preWrite = preWriteIndex(calls);
  assert.ok(preWrite >= 0, 'the durability write ran');
  assert.ok(calls[preWrite].every(arg => String(arg).length < 1000),
    'no argv argument carries the body — it rides stdin');
  assert.equal(graphqlWrites.length, 1);
  assert.ok(graphqlWrites[0].length > 131072, 'the stdin payload carries the whole body');
  // N3: the pre-wait record is master's incomplete record verbatim except
  // the reason text and the named reset — same episodes, same observedAt. It
  // also carries the #8138 checkpoint, unmoved: this legacy record's open
  // episode starts after the scan floor, so the checkpoint sits at the floor,
  // and PR 2's read never finished, so the pool is empty.
  const expected = render(readRecord({ body: recordBody, user: { login: 'sachiniyer' } }).episodes, t(10), {
    at: t(10),
    reason: 'a rate-limit refusal outlived its retries; the sweep is waiting for the core quota reset',
    quotaResetAt: '2026-11-29T04:35:00.000Z',
    quotaResetPool: 'core',
    observedAt: '2026-11-29T03:00:00.000Z',
  }, { v: 3, k: '2026-09-04T23:59:59.999Z', at: null, events: {} });
  assert.equal(graphqlWrites[0], expected);
  assert.deepEqual(sleeps, [60000, 60000, 60000, 370000]);
});

test('#7967: later exhaustions share one sleep budget; the overrun gives up naming its reset', async () => {
  // One exhaustion waited out — inside the per-wait bound and the budget,
  // preceded by its durable write — then a second whose reset wait cannot
  // fit what is left of the budget: the first wait charged 370s and the
  // second round's retries another 180s (post-wait sleeps charge whole),
  // so 350s is left and the second reset's 490s wait does not start. That
  // give-up is still a rate-limit give-up: it probes once and names the
  // reset.
  const offsets = [6 * 60000, 8 * 60000];
  let probeIndex = 0;
  const { calls, writes, sleeps, probes, graphqlWrites, budget } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { '/pulls/2/comments': 4, '/issues/2/comments': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 0,
      reset: clock.resetEpochAhead(offsets[Math.min(probeIndex++, offsets.length - 1)]) } } }),
  });
  assert.equal(callCount(calls, '/pulls/2/comments'), 5);
  assert.equal(callCount(calls, '/issues/2/comments'), 4,
    'the second exhaustion never retries past what is left of the budget');
  assert.equal(probes, 2, 'each rate-limit give-up probes once, whichever bound triggered it');
  assert.equal(graphqlWrites.length, 1, 'one waited reset, one durable write');
  assert.match(graphqlWrites[0], /sweep incomplete/);
  assert.ok(graphqlWrites[0].includes('resets at'));
  assert.deepEqual(sleeps,
    [60000, 60000, 60000, 370000, 60000, 60000, 60000],
    'the first wait fits the budget; the second reset\'s 490s wait does not');
  // The invariant: the CHARGED sleeps — the waited reset and everything
  // after it — sum inside the budget; the pre-wait retries were master's
  // own and charge nothing.
  const charged = sleeps.slice(3).reduce((total, ms) => total + ms, 0);
  assert.ok(charged <= budget, `${charged}ms of added sleep exceeded the ${budget}ms budget`);
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.ok(writes[0].includes('The core quota resets at 2026-11-29T04:46:10.000Z'),
    'the record names the reset it could not wait for');
});

test('#7967: a non-rate-limit 403 is never retried, never probed, never waited', async () => {
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    throwing: ghFailure('gh: Forbidden. This integration is not allowed to read that. (HTTP 403)'),
    failing: { '/pulls/2/reviews': 10 },
    probeFor: () => { throw new Error('the probe must not run'); },
  });
  assert.equal(callCount(calls, '/pulls/2/reviews'), 1,
    'a permissions-style 403 is a verdict — it is never retried as a rate limit');
  assert.equal(probes, 0, 'no quota probe runs for a non-rate-limit 403');
  assert.equal(graphqlWrites.length, 0, 'no durability write is attempted');
  assert.deepEqual(sleeps, [], 'no sleep at all');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
});

test('#7967: a secondary limit that surfaces a retry delay is honored, bounded', async () => {
  // gh does not print Retry-After today, but if a refusal's message ever
  // names one ("retry after 90 seconds"), the sweep honors it — still inside
  // the bounded retry schedule, and charged to the run deadline like every
  // other sleep.
  for (const [name, stderr, expected] of [
    ['a delay in seconds is honored',
      'gh: You have exceeded a secondary rate limit. Please retry after 90 seconds. (HTTP 403)',
      [90000, 90000]],
    ['a date is not a number of seconds — the 60s floor stands',
      'gh: You have exceeded a secondary rate limit. Please retry after 2026-11-29T05:00:00Z. (HTTP 403)',
      [60000, 60000]],
    ['a bare number with no unit is not a delay either',
      'gh: You have exceeded a secondary rate limit. Retry after 90. (HTTP 403)',
      [60000, 60000]],
  ]) {
    const { calls, sleeps } = await runRateLimitedSweep({
      throwing: ghFailure(stderr),
      failing: { '/pulls/2/reviews': 2 },
      probeFor: () => { throw new Error('the probe must not run'); },
    });
    assert.equal(callCount(calls, '/pulls/2/reviews'), 3, name);
    assert.deepEqual(sleeps, expected, name);
  }
});

test('#7967: a surfaced retry delay that exceeds the remaining budget is not slept', async () => {
  // A 500s test budget: the first refusal lands ~04:26 and its surfaced 600s
  // retry delay charges 540s beyond master's own 60s floor — more than is
  // left — so the call gives up rather than sleeping. That give-up is still
  // a rate-limit give-up — it probes once.
  const { calls, writes, sleeps, probes } = await runRateLimitedSweep({
    throwing: ghFailure('gh: You have exceeded a secondary rate limit. Please retry after 600 seconds. (HTTP 403)'),
    failing: { '/pulls/2/reviews': 4 },
    sleepBudgetMs: 500000,
    probeFor: () => ({ resources: { core: { remaining: 4999, reset: 1764000000 } } }),
  });
  assert.equal(callCount(calls, '/pulls/2/reviews'), 1,
    'the retry-after is charged to the shared budget — it does not start');
  assert.equal(probes, 1, 'the budget give-up still probes once');
  assert.deepEqual(sleeps, []);
  assert.match(writes[0], /incomplete/i);
});

test('#7967: once the run has waited a reset, every later sleep — back-offs included — is budget-capped', async () => {
  // Y1's second half: master's retries are free only until the first wait.
  // First exhaustion: master's 3×60s retries (uncharged) + a 430s waited
  // reset — 470s of the 900s budget left. Second: its charged retries leave
  // 290s and a nearer reset is waited out (250s — a second durable write),
  // leaving 40s. Third: the very first 60s back-off cannot fit — a
  // post-wait veto — and that give-up still probes once and names the
  // reset. (Under round 1 this assertion was `probes === 0` — the stop-rule
  // scope change makes every rate-limit give-up probe.)
  const offsets = [7 * 60000, 4 * 60000, 8 * 60000];
  let probeIndex = 0;
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { '/pulls/2/comments': 4, '/issues/2/comments': 4, '/pulls/2/reviews': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 0,
      reset: clock.resetEpochAhead(offsets[Math.min(probeIndex++, offsets.length - 1)]) } } }),
  });
  assert.equal(probes, 3, 'one probe per give-up — two waits taken, then the budget veto');
  assert.equal(callCount(calls, '/pulls/2/reviews'), 1,
    'the third exhaustion\'s first back-off cannot fit the 40s left — it never retries');
  assert.equal(graphqlWrites.length, 2, 'two waited resets, two durable writes');
  assert.deepEqual(sleeps,
    [60000, 60000, 60000, 430000, 60000, 60000, 60000, 250000],
    'free pre-wait retries, the first wait, charged retries, the second wait — then nothing fits');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.ok(writes[0].includes('The core quota resets at 2026-11-29T04:51:20.000Z'),
    'the budget-veto give-up still names the reset the probe read');
});

test('#7967: a pathological hour keeps master\'s own retries — the budget vetoes none of them (Y1)', async () => {
  // 16 calls each take one recoverable secondary-limit refusal (one shot
  // per route). Master sleeps 16×60s and writes "complete"; a budget that
  // capped master's own back-offs would give up at minute ~31 and write
  // "unknown". The budget bounds only sleeps master's schedule would never
  // take.
  const fivePulls = (route, args = []) => {
    if (args.includes('--method')) return { id: 42, html_url: 'https://example.com/record' };
    if (route.includes('/issues/3932/comments')) return [];
    if (route.includes('/pulls?')) return [2, 3, 4, 5, 6].map(number =>
      ({ number, created_at: t(0), updated_at: t(9), merged_at: t(8), head: { sha: head } }));
    if (route.includes('/issues/2/comments')) return [comment(2, limits[1])];
    if (/\/(pulls|issues)\/\d+\/(comments|reviews)/.test(route)) return [];
    throw new Error(`unstubbed route ${route}`);
  };
  const { writes, sleeps, probes } = await runRateLimitedSweep({
    fixture: fivePulls,
    throwing: ghFailure('gh: You have exceeded a secondary rate limit. (HTTP 403)'),
    failing: Object.fromEntries(
      ['issues/3932', 'pulls?', 'pulls/2/comments', 'issues/2/comments', 'pulls/2/reviews',
        'pulls/3/comments', 'issues/3/comments', 'pulls/3/reviews',
        'pulls/4/comments', 'issues/4/comments', 'pulls/4/reviews',
        'pulls/5/comments', 'issues/5/comments', 'pulls/5/reviews',
        'pulls/6/comments', 'issues/6/comments'].map(key => [key, 1])),
    probeFor: () => { throw new Error('the probe must not run'); },
  });
  assert.deepEqual(sleeps, Array(16).fill(60000),
    'every recoverable secondary refusal takes master\'s 60s retry — none is budget-vetoed');
  assert.equal(probes, 0, 'no call outlives its retries — no give-up, no probe');
  assert.equal(writes.length, 1);
  assert.doesNotMatch(writes[0], /incomplete/i, 'the sweep writes "complete", not "unknown"');
});

test('#7967: a 502 at minute 30 of a healthy scan still retries — wall clock is no bound', async () => {
  // The regression the sleep budget replaces: a wall-clock deadline let a
  // scan past minute 15 keep no ordinary retry. A transient 502 arriving 30
  // minutes in gets master's transport schedule, charged to the budget.
  const { calls, writes, sleeps } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    transient: { '/pulls/2/reviews': 1 },
    clockAdvanceOn: { part: '/pulls?', ms: 30 * 60000 },
    probeFor: () => { throw new Error('the probe must not run'); },
  });
  assert.equal(callCount(calls, '/pulls/2/reviews'), 2,
    'a 502 at minute 30 retries on master\'s schedule — a wall-clock bound would have vetoed it');
  assert.deepEqual(sleeps, [2000]);
  assert.equal(writes.length, 1);
  assert.doesNotMatch(writes[0], /incomplete/i);
});

test('#7967: the final write keeps master\'s own retry schedule — no reset wait, charged to the same budget', async () => {
  // A 35-minute scan leaves wall-clock bounds meaningless — under the sleep
  // budget nothing about the clock matters: a transient 502 on the record
  // PATCH still retries on master's schedule (X1).
  const { writes, sleeps, writeCalls } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    transient: { '/issues/comments': 1 },
    clockAdvanceOn: { part: '/pulls?', ms: 35 * 60000 },
    probeFor: () => { throw new Error('the probe must not run'); },
  });
  assert.equal(writeCalls.filter(w => w.kind === 'rest').length, 2,
    'the PATCH retries once and lands');
  assert.equal(writes.length, 1, 'the retried write is the only body recorded');
  assert.doesNotMatch(writes[0], /incomplete/i);
  assert.deepEqual(sleeps, [2000], 'the retry took the transport schedule');
});

test('#7967: the final write takes no reset wait — a rate-limited PATCH keeps master\'s schedule only', async () => {
  // X3: a rate-limit give-up on the record PATCH probes once and names the
  // reset like any give-up, but never waits a reset out and never touches
  // the durability write — the write's own bounded retries are all it gets,
  // charged to the same budget.
  const { sleeps, probes, graphqlWrites, writeCalls, threw } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { 'write:/issues/comments': 4 },
    allowThrow: true,
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(2 * 60000) } } }),
  });
  assert.ok(threw, 'a rate-limited final write gives up to the sweep, which propagates the refusal');
  assert.equal(probes, 1, 'the write\'s give-up probes once, like every rate-limit give-up');
  assert.equal(graphqlWrites.length, 0,
    'no durability write is attempted — the wait path is for scan calls only');
  assert.equal(writeCalls.filter(w => w.kind === 'rest').length, 4,
    'master\'s own retry count on the write — no waited retry joins it');
  assert.deepEqual(sleeps, [60000, 60000, 60000],
    'the 60s floors, and no reset wait even though the probe showed a near reset');
});

test('#7967: the final write\'s own retries charge to the same budget — and stop when it is spent', async () => {
  // A waited reset has happened, so post-wait sleeps charge whole. Budget
  // spent by the wait: 370s of a 400s test budget, 30s left. The record
  // PATCH then 502s: the 2s and 8s retries fit what is left, the 30s retry
  // does not — the write gives up exactly as a scan call does (X1) and the
  // sweep surfaces the failure rather than sleeping past the bound.
  const { sleeps, probes, writeCalls, budget, threw } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { '/pulls/2/comments': 4 },
    transient: { '/issues/comments': 10 },
    sleepBudgetMs: 400000,
    allowThrow: true,
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.ok(threw, 'the write\'s exhausted retries propagate the 502 out of the sweep');
  assert.equal(probes, 1, 'one probe — for the scan\'s rate-limit give-up, none for the 502 write');
  assert.equal(writeCalls.filter(w => w.kind === 'rest').length, 3,
    'three PATCH attempts — the vetoed 30s retry never ran');
  assert.ok(writeCalls.filter(w => w.kind === 'rest').every(w => w.method === 'PATCH'));
  assert.deepEqual(sleeps, [60000, 60000, 60000, 370000, 2000, 8000]);
  const charged = sleeps.slice(3).reduce((total, ms) => total + ms, 0);
  assert.ok(charged <= budget,
    'the waited reset plus the write\'s retries — the sleeps after the wait — stay inside the budget');
});

test('#7967: the pre-wait write only ever updates the existing record — a create is never how it waits (X4)', async () => {
  // Whatever pool the refused call drew from, the durability write is a
  // mutation of THIS run's record — updateIssueComment on its node id, or a
  // REST PATCH on its comment id. A write that POSTs a second record would
  // fail every later sweep on "Multiple outage records".
  for (const [name, fixture, failing, probeFor] of [
    ['a core refusal rides graphql by node id', withRecord(outageScanFixture),
      { '/pulls/2/reviews': 4 },
      clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } })],
    ['a graphql refusal rides REST by comment id', withRecord(commitRowFixture),
      { graphql: 4 },
      clock => ({ resources: {
        core: { remaining: 4999, reset: clock.resetEpochAhead(30 * 60000) },
        graphql: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } })],
  ]) {
    const { calls, writeCalls } = await runRateLimitedSweep({ fixture, failing, probeFor });
    const posts = calls.filter(args => args.includes('--method') &&
      args[args.indexOf('--method') + 1] === 'POST');
    assert.equal(posts.length, 0,
      `${name}: no call in the run creates a second record`);
    const durable = writeCalls[0];
    assert.ok(durable, `${name}: the wait was taken — a durability write exists`);
    if (durable.kind === 'graphql') {
      assert.equal(durable.id, 'IC_42',
        `${name}: the mutation targets the existing record's node id`);
    } else {
      assert.equal(durable.method, 'PATCH', `${name}: PATCHes, never POSTs`);
      assert.match(durable.route, /\/issues\/comments\/42$/,
        `${name}: the PATCH targets the existing record's comment id`);
    }
  }
});

test('#7967: a dry-run preview never performs the pre-wait write — no wait, no mutation', async () => {
  process.argv.push('--dry-run');
  const log = console.log;
  console.log = () => {};
  try {
    const { graphqlWrites, writes, sleeps } = await runRateLimitedSweep({
      fixture: withRecord(outageScanFixture),
      failing: { '/pulls/2/reviews': 4 },
      probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
    });
    assert.equal(graphqlWrites.length, 0,
      'a documented preview cannot overwrite the live record before a wait');
    assert.deepEqual(sleeps, [60000, 60000, 60000],
      'dry-run gives up as today rather than waiting out the reset');
    assert.equal(writes.length, 0, 'the final write prints instead of writing');
  } finally {
    console.log = log;
    process.argv.splice(process.argv.indexOf('--dry-run'), 1);
  }
});

test('#7967: a graphql give-up names the graphql pool, not core', async () => {
  // W3: the give-up text must say which pool is exhausted — a graphql-pool
  // refusal with a far reset gives up naming graphql.
  const { writes, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(commitRowFixture),
    failing: { graphql: 4 },
    probeFor: clock => ({ resources: {
      core: { remaining: 4999, reset: clock.resetEpochAhead(30 * 60000) },
      graphql: { remaining: 0, reset: clock.resetEpochAhead(40 * 60000) },
    } }),
  });
  assert.equal(graphqlWrites.length, 0, 'the reset is too far to wait — no durability write');
  assert.match(writes[0], /The graphql quota resets at 2026-11-29T05:09:00\.000Z/);
  assert.doesNotMatch(writes[0], /The core quota resets at/);
  const incomplete = incompleteRecordOf(writes[0]);
  assert.equal(incomplete.quotaResetPool, 'graphql');
  assert.equal(incomplete.quotaResetAt, '2026-11-29T05:09:00.000Z');
});

test('#7967: the reset wait lands past the reset second plus jitter', async () => {
  // W7: the wait is reset + the 10s margin + a small jitter, so the retried
  // call does not land on the reset second itself.
  const { sleeps, graphqlWrites } = await runRateLimitedSweep({
    fixture: withRecord(outageScanFixture),
    failing: { '/pulls/2/reviews': 4 },
    jitter: () => 5000,
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(graphqlWrites.length, 1, 'the wait still happens with jitter inside the bound');
  assert.deepEqual(sleeps, [60000, 60000, 60000, 375000],
    'the wait is reset + 10s margin + the injected 5s jitter');
});

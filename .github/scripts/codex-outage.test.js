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
  const api = async (route, options = {}) => {
    if (options.method) {
      writes.push(options.method);
      record = { id: 42, user: { login: 'sachiniyer' }, body: options.body };
      return record;
    }
    if (route.includes('/issues/3932/comments')) return record ? [record] : [];
    if (route.includes('/pulls?')) return [{ number: 2, updated_at: t(9), merged_at: t(8), head: { sha: head } }];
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
  await sweep(api, 'owner/repo', t(8));
  const closed = readRecord(record).episodes;
  assert.equal(closed[0].end, t(6));
  assert.deepEqual(closed[0].merged, [2]);
  pulls = [];
  await sweep(api, 'owner/repo', tomorrow(7));
  assert.deepEqual(readRecord(record).episodes, closed);
  assert.deepEqual(methods, ['POST', 'PATCH', 'PATCH']);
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
    const answer = handler(args[1], args);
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
// The give-up path now probes for that reset, writes this run's incomplete
// record through the GraphQL pool the core exhaustion cannot refuse, and only
// then waits it out inside a bound; the injected clock below runs the
// scenario with no real network or sleep.
const RATE_LIMIT_403 = 'gh: API rate limit exceeded for user ID 38194905 (HTTP 403)';

// gh's real message shape (#7967 R2): `Command failed: gh api <route>
// --paginate --jq @json` plus a multi-line stderr carrying a request ID —
// over 300 characters, so the sweep's 300-char reason slice would eat a
// reset appended to the message.
const realRateLimit403 = (route) => {
  const stderr = 'gh: API rate limit exceeded for user ID 38194905. If you reach out to GitHub Support for help, ' +
    'please include the request ID E5FD:1A2B3C:4D5E6F:789ABC:692A1B2C and the timestamp 2026-11-29T04:29:23Z. (HTTP 403)';
  return Object.assign(new Error(`Command failed: gh api ${route} --paginate --jq @json\n${stderr}`),
    { stderr, status: 1 });
};

function fakeRateLimitClock(start) {
  let nowMs = Date.parse(start);
  return {
    now: () => nowMs,
    advance: (ms) => { nowMs += ms; },
    // The core reset the probe reports: a fixed instant `offsetMs` ahead of
    // whenever the give-up path asks, as unix seconds.
    resetEpochAhead: (offsetMs) => Math.floor((nowMs + offsetMs) / 1000),
  };
}

// A scan fixture whose #3932 record already exists, with the node id the
// pre-wait updateIssueComment write needs.
const recordScanFixture = (route, args = []) => {
  if (route.includes('/issues/3932/comments') && !args.includes('--method')) {
    return [{ id: 42, node_id: 'IC_42', user: { login: 'sachiniyer' },
      body: render([], '2026-11-29T03:00:00.000Z') }];
  }
  return outageScanFixture(route, args);
};

// `failing` maps route parts to a rejection count: each matching call throws
// the incident's rate-limit 403 that many times before answering. A `write:`
// prefix narrows a part to method-carrying calls only — the record-read and
// record-create routes share a part, so failing the create alone needs it.
// `probeFor(clock)` answers `gh api rate_limit` each time the give-up path
// probes; it may return the status object, a raw body string, or throw.
// `graphql.throws` makes every GraphQL call fail (the pre-wait write then
// vetoes the wait). `realMessage` throws gh's real long message shape.
async function runRateLimitedSweep({ probeFor, failing = {}, fixture = recordScanFixture, graphql = {}, realMessage }) {
  const clock = fakeRateLimitClock('2026-11-29T04:26:00.000Z');
  const sleeps = [];
  let probes = 0;
  const left = new Map(Object.entries(failing));
  const graphqlWrites = [];
  const { calls, writes, execFileSync } = fakeGh((route, args) => {
    if (route === 'rate_limit') { probes += 1; return probeFor(clock); }
    if (route === 'graphql') {
      const query = args.find(a => String(a).startsWith('query=')) || '';
      const bodyArg = args.find(a => String(a).startsWith('body='));
      if (bodyArg) graphqlWrites.push(bodyArg.slice(5));
      if (graphql.throws) throw ghFailure(graphql.throws);
      if (query.includes('updateIssueComment')) return { data: { updateIssueComment: { clientMutationId: null } } };
      if (query.includes('addComment')) {
        return { data: { addComment: { commentEdge: { node: { id: 'IC_new', databaseId: 4242 } } } } };
      }
      if (query.includes('issue(number')) return { data: { repository: { issue: { id: 'I_3932' } } } };
      return { data: { repository: { pullRequest: { timelineItems: {
        pageInfo: { hasNextPage: false, endCursor: null }, nodes: [] } } } } };
    }
    const part = [...left.keys()].find(key => {
      const writeOnly = key.startsWith('write:');
      return route.includes(writeOnly ? key.slice(6) : key) &&
        (!writeOnly || args.includes('--method'));
    });
    if (part && left.get(part) > 0) {
      left.set(part, left.get(part) - 1);
      throw realMessage ? realRateLimit403(route) : ghFailure(RATE_LIMIT_403);
    }
    return fixture(route, args);
  });
  const api = createGhApi({ execFileSync,
    sleep: async ms => { sleeps.push(ms); clock.advance(ms); },
    now: clock.now, delays: [0, 0, 0], log: () => {} });
  await sweep(api, 'owner/repo', t(10));
  return { calls, writes, sleeps, probes, graphqlWrites };
}
// Index of the first pre-wait durability write in the recorded calls.
const preWriteIndex = (calls) => calls.findIndex(args =>
  args[1] === 'graphql' && args.some(a => String(a).startsWith('body=')));
const lastCallIndex = (calls, part) => calls
  .map((args, i) => String(args[1]).includes(part) ? i : -1).filter(i => i >= 0).at(-1);

test('#7967: a core reset inside the bound is waited out — the incident\'s shape completes', async () => {
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    failing: { '/pulls/2/reviews': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(callCount(calls, '/pulls/2/reviews'), 5,
    'four rejections on today\'s schedule, then the waited retry answers');
  assert.equal(probes, 1, 'the quota probe runs once, at the give-up point');
  // R1: before the wait, this run's incomplete record is written through the
  // GraphQL pool, naming the reset it is about to wait out.
  const preWrite = preWriteIndex(calls);
  assert.ok(preWrite >= 0 && preWrite < lastCallIndex(calls, '/pulls/2/reviews'),
    'the incomplete record is durable before the waited retry');
  assert.ok(calls[preWrite].includes('id=IC_42'), 'the write updates the existing record by node id');
  assert.equal(graphqlWrites.length, 1);
  assert.match(graphqlWrites[0], /sweep incomplete/);
  assert.ok(graphqlWrites[0].includes('2026-11-29T04:35:00.000Z'), 'the pre-wait record names the reset');
  assert.deepEqual(sleeps, [60000, 60000, 60000, 370000],
    'the three 60s retries, then a wait for the reset plus margin');
  assert.equal(writes.length, 1);
  assert.doesNotMatch(writes[0], /incomplete/i);
  assert.match(writes[0], /unavailable since 2026-09-05T02/);
});

test('#7967: with no record yet the pre-wait write creates it, and the final write still updates one comment', async () => {
  const { calls, writes, sleeps, graphqlWrites } = await runRateLimitedSweep({
    fixture: outageScanFixture,
    failing: { '/pulls/2/reviews': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(graphqlWrites.length, 1, 'addComment writes this run\'s incomplete record before the wait');
  assert.ok(calls.some(args => args.some(a => String(a).includes('issue(number'))),
    'the issue\'s node id is fetched for the create');
  // The created comment's databaseId is registered, so the end-of-sweep write
  // PATCHes it — never a second comment.
  assert.ok(calls.some(args => String(args[1]).includes('/issues/comments/4242') && args.includes('--method')),
    'the end-of-sweep write updates the comment the pre-wait created');
  assert.equal(calls.filter(args => String(args[1]).includes('/issues/3932/comments') && args.includes('--method')).length, 0,
    'no second comment is POSTed');
  assert.deepEqual(sleeps.slice(3), [370000]);
  assert.equal(writes.length, 1);
  assert.doesNotMatch(writes[0], /incomplete/i);
});

test('#7967: a failed pre-wait write vetoes the wait — today\'s give-up, naming the reset', async () => {
  const resetIso = '2026-11-29T04:35:00.000Z';
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    graphql: { throws: 'gh: Something went wrong while executing your query. (HTTP 502)' },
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

test('#7967: a reset between the bound and the budget is not waited, and the record names it', async () => {
  const resetIso = '2026-11-29T04:44:10.000Z';
  const { writes, sleeps, probes } = await runRateLimitedSweep({
    failing: { '/pulls/2/reviews': 4 },
    probeFor: () => ({ resources: { core: { remaining: 0, reset: Date.parse(resetIso) / 1000 } } }),
  });
  assert.equal(probes, 1);
  assert.deepEqual(sleeps, [60000, 60000, 60000],
    'the reset sits inside the shared budget but past the per-wait bound — no wait');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.ok(writes[0].includes(resetIso), 'the record names the reset it declined to wait for');
});

test('#7967: the reset instant survives into the record in gh\'s real 300-char message shape', async () => {
  const resetIso = '2026-11-29T04:59:22.000Z';
  const { writes, sleeps } = await runRateLimitedSweep({
    realMessage: true,
    failing: { '/pulls/2/reviews': 4 },
    probeFor: () => ({ resources: { core: { remaining: 0, reset: Date.parse(resetIso) / 1000 } } }),
  });
  assert.deepEqual(sleeps, [60000, 60000, 60000]);
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  const record = readRecord({ body: writes[0], user: { login: 'sachiniyer' } });
  assert.equal(record.incomplete.quotaResetAt, resetIso,
    'the reset travels its own field — the sliced reason cannot truncate it away');
  assert.ok(writes[0].includes(resetIso), 'the human-readable record names the reset');
  assert.ok(record.incomplete.reason.length <= 300);
});

test('#7967: a past or already-reset instant never waits and never spends budget', async () => {
  for (const [name, resetIso] of [
    ['a reset a minute in the past', '2026-11-29T04:28:00.000Z'],
    // A local clock already past reset+margin (skewed ahead of GitHub's).
    ['a reset the local clock has passed', '2026-11-29T04:28:50.000Z'],
  ]) {
    const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
      failing: { '/pulls/2/reviews': 4 },
      probeFor: () => ({ resources: { core: { remaining: 0, reset: Date.parse(resetIso) / 1000 } } }),
    });
    assert.equal(probes, 1, name);
    assert.equal(callCount(calls, '/pulls/2/reviews'), 4,
      `${name}: no wait-and-retry cycle spins on a reset that already passed`);
    assert.deepEqual(sleeps, [60000, 60000, 60000], `${name}: today's schedule, no reset wait`);
    assert.equal(graphqlWrites.length, 0, `${name}: no durability write is attempted for a wait that never happens`);
    assert.match(writes[0], /incomplete/i, name);
  }
});

test('#7967: an out-of-range or unreadable probe answer keeps today\'s give-up and its reason', async () => {
  for (const [name, probeFor] of [
    ['an out-of-range reset', () => ({ resources: { core: { remaining: 0, reset: 1e13 } } })],
    ['a probe that fails', () => { throw ghFailure('gh: Forbidden (HTTP 403)'); }],
    ['a probe answer that is not JSON', () => 'not json'],
  ]) {
    const { writes, sleeps, probes } = await runRateLimitedSweep({
      failing: { '/pulls/2/reviews': 4 }, probeFor });
    assert.equal(probes, 1, `${name}: the probe still runs at the give-up point`);
    assert.deepEqual(sleeps, [60000, 60000, 60000],
      `${name}: today's bounded retries run unchanged and stop`);
    assert.equal(writes.length, 1);
    assert.match(writes[0], /incomplete/i, name);
    assert.match(writes[0], /rate limit/i,
      `${name}: the original rate-limit reason survives — a probe-parse failure never replaces it`);
    assert.doesNotMatch(writes[0], /Invalid time value/, name);
    assert.equal(readRecord({ body: writes[0], user: { login: 'sachiniyer' } }).incomplete.quotaResetAt,
      undefined, `${name}: nothing is named that could not be read`);
  }
});

test('#7967: core quota remaining means a secondary limit — today\'s schedule runs', async () => {
  const { writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    failing: { '/pulls/2/reviews': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 3821, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(probes, 1);
  assert.deepEqual(sleeps, [60000, 60000, 60000],
    'a secondary/abuse limit publishes no usable reset — the bounded retries run and stop');
  assert.equal(graphqlWrites.length, 0, 'no durability write: no reset wait was on the table');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.equal(readRecord({ body: writes[0], user: { login: 'sachiniyer' } }).incomplete.quotaResetAt,
    undefined, 'no core exhaustion was observed to name');
});

test('#7967: a later core exhaustion after a reset wait is bounded the same way', async () => {
  // Two exhaustions waited out (each inside B and the shared budget, each
  // preceded by its durable write), then a third whose reset would push total
  // reset-waiting past the budget — that one gives up naming its reset, so
  // waiting can never loop forever.
  const offsets = [6 * 60000, 8 * 60000, 7 * 60000];
  let probeIndex = 0;
  const probeFor = clock => ({ resources: { core: { remaining: 0,
    reset: clock.resetEpochAhead(offsets[Math.min(probeIndex++, offsets.length - 1)]) } } });
  const { calls, writes, sleeps, probes, graphqlWrites } = await runRateLimitedSweep({
    failing: { '/pulls/2/comments': 4, '/issues/2/comments': 4, '/pulls/2/reviews': 4 },
    probeFor,
  });
  assert.equal(callCount(calls, '/pulls/2/comments'), 5);
  assert.equal(callCount(calls, '/issues/2/comments'), 5);
  assert.equal(callCount(calls, '/pulls/2/reviews'), 4, 'the third exhaustion is never answered');
  assert.equal(probes, 3);
  assert.equal(graphqlWrites.length, 2, 'each waited reset re-stamps the durable record first');
  assert.ok(graphqlWrites.every(body => /sweep incomplete/.test(body) && body.includes('resets at')));
  assert.deepEqual(sleeps,
    [60000, 60000, 60000, 370000, 60000, 60000, 60000, 490000, 60000, 60000, 60000],
    'each later rejection waits within the same bound; the budget drains and the third gives up');
  assert.equal(writes.length, 1);
  assert.match(writes[0], /incomplete/i);
  assert.ok(writes[0].includes('2026-11-29T04:56:20.000Z'),
    'the record names the reset it could not wait for');
});

test('#7967: a rate-limited record-create POST is retargeted to PATCH the comment the pre-wait wrote', async () => {
  // The create-POST itself exhausts its retries: the pre-wait write creates
  // the record through GraphQL, and the pending call's retry must PATCH that
  // comment — replaying the POST would leave a second record the next sweep
  // aborts on.
  const { calls, writes, sleeps, graphqlWrites } = await runRateLimitedSweep({
    fixture: outageScanFixture,
    failing: { 'write:issues/3932/comments': 4 },
    probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
  });
  assert.equal(graphqlWrites.length, 1, 'the pre-wait addComment writes the durable record');
  const createPosts = calls.filter(args =>
    String(args[1]).includes('issues/3932/comments') && args.includes('--method'));
  assert.equal(createPosts.length, 4, 'the create-POST is never replayed after the wait');
  assert.ok(calls.some(args => String(args[1]).includes('issues/comments/4242') && args.includes('--method')),
    'the retried call PATCHes the comment the pre-wait write created');
  assert.deepEqual(sleeps.slice(3), [370000]);
  assert.equal(writes.length, 1);
  assert.doesNotMatch(writes[0], /incomplete/i, 'the final PATCH lands the complete record in place');
});

test('#7967: a dry-run preview never performs the pre-wait write — no wait, no mutation', async () => {
  process.argv.push('--dry-run');
  const log = console.log;
  console.log = () => {};
  try {
    const { graphqlWrites, writes, sleeps } = await runRateLimitedSweep({
      failing: { '/pulls/2/reviews': 4 },
      probeFor: clock => ({ resources: { core: { remaining: 0, reset: clock.resetEpochAhead(6 * 60000) } } }),
    });
    assert.equal(graphqlWrites.length, 0,
      'a documented preview cannot overwrite or create the live record');
    assert.deepEqual(sleeps, [60000, 60000, 60000],
      'dry-run gives up as today rather than waiting out the reset');
    assert.equal(writes.length, 0, 'the final write prints instead of writing');
  } finally {
    console.log = log;
    process.argv.splice(process.argv.indexOf('--dry-run'), 1);
  }
});

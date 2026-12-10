const assert = require('node:assert/strict');
const test = require('node:test');
const { latestMacosVerdict, gateRelease } = require('./macos-verdict.js');

// runs: newest first; each {id, head_sha, jobs: [{name,status,conclusion,steps}]}
const fakeGithub = (runs, { failJobs = false } = {}) => ({
  rest: { actions: {
    listWorkflowRuns: async () => ({ data: { workflow_runs: runs.map(({ jobs, ...r }) => r) } }),
    listJobsForWorkflowRun: async ({ run_id }) => {
      if (failJobs) throw new Error('502');
      return { data: { jobs: runs.find((r) => r.id === run_id).jobs } };
    },
  } },
});
// The job carries continue-on-error (owner decision 2026-12-10, #6631), so the
// API reports a failed leg's job conclusion as `success` and the real outcome
// lives in the steps. `step` defaults to the job's own conclusion — the shape
// a pre-continue-on-error run reported.
const mac = (status, conclusion, step) => ({
  name: 'Test (macOS)', status, conclusion,
  steps: [{ conclusion: step === undefined ? conclusion : step }],
  html_url: 'u', completed_at: 't',
});
const run = (id, ...jobs) => ({ id, head_sha: String(id).repeat(10), jobs });
const ask = (runs, o) => latestMacosVerdict({ github: fakeGithub(runs, o), owner: 'o', repo: 'r' });

test('the newest run whose macOS job completed decides; cancelled/in-progress jobs are skipped', async () => {
  const v = await ask([
    run(5, mac('in_progress', null)),
    run(4, mac('completed', 'cancelled')),
    // continue-on-error's masked shape: the job reads success, a step failed.
    run(3, mac('completed', 'success', 'failure')),
    run(2, mac('completed', 'success')),
  ]);
  assert.equal(v.verdict, 'failure');
  assert.equal(v.runId, 3);
});

test('an unmasked red job conclusion (failure, timed_out) reads as failure too', async () => {
  for (const conclusion of ['failure', 'timed_out']) {
    const v = await ask([run(3, mac('completed', conclusion))]);
    assert.equal(v.verdict, 'failure', conclusion);
  }
});

test('a run still going counts once its macOS job is done; no verdict is null', async () => {
  const v = await ask([run(9, { name: 'Build', status: 'queued' }, mac('completed', 'success'))]);
  assert.equal(v.verdict, 'success');
  assert.equal(await ask([run(1, mac('completed', 'cancelled')), run(2)]), null);
});

test('release advisory: red warns, green notices, no verdict warns — nothing fails', async () => {
  const mk = () => { const out = { failed: [], warn: [], notice: [] };
    return { out, core: { setFailed: (m) => out.failed.push(m), warning: (m) => out.warn.push(m), notice: (m) => out.notice.push(m) } }; };
  const ctx = { repo: { owner: 'o', repo: 'r' } };
  for (const [runs, expect, match] of [
    [[run(3, mac('completed', 'success', 'failure'))], 'warn', /RED .*advisory only/],
    [[run(3, mac('completed', 'success'))], 'notice', /green/],
    [[run(3, mac('completed', 'cancelled'))], 'warn', /No completed/],
  ]) {
    const { out, core } = mk();
    await gateRelease({ github: fakeGithub(runs), core, context: ctx });
    assert.equal(out[expect].length, 1, expect);
    assert.match(out[expect][0], match, expect);
    for (const other of ['failed', 'warn', 'notice'].filter((k) => k !== expect)) assert.equal(out[other].length, 0, `${expect}: ${other}`);
  }
});

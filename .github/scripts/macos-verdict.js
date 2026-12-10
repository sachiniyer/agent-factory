// The latest COMPLETED verdict of master's `Test (macOS)` job — the only place
// the darwin test suite runs. Neither Build nor Lint sees it on master: a master
// pr.yml run's Build is cancelled with the run, so a red macOS job merged
// unnoticed (#5818, #5947).
//
// ADVISORY for now (owner decision 2026-12-10, #6631): GitHub's hosted macOS
// runners keep cancelling queued jobs before they start, so the leg can be red
// or absent for no code reason. The job itself is report-only — not in Build's
// `needs`, and `continue-on-error` — and every consumer of this helper now
// warns rather than blocks: the auto-merger logs a red verdict instead of
// halting non-fix-master merges, and the release workflows warn instead of
// refusing to cut a release.
//
// Walks master's recent pr.yml runs newest-first and returns the first one whose
// macOS job reached success/failure. A run that is still in progress counts when
// its macOS job is already done; a cancelled job says nothing and is skipped.
//
// The job's own `conclusion` can no longer tell green from red on its own:
// `continue-on-error` lifts a failed job's reported conclusion to `success`
// (steps keep their pre-continue-on-error `outcome`). The real verdict is read
// from the job's steps — a red suite still reports its failed step.
const WORKFLOW = "pr.yml";
const JOB_NAME = "Test (macOS)";
const MAX_RUNS = 8;
const RED = new Set(["failure", "timed_out"]);

async function latestMacosVerdict({ github, owner, repo, branch = "master", maxRuns = MAX_RUNS }) {
  const res = await github.rest.actions.listWorkflowRuns({
    owner, repo, workflow_id: WORKFLOW, branch, per_page: maxRuns,
  });
  for (const run of res.data.workflow_runs.slice(0, maxRuns)) {
    const jobs = await github.rest.actions.listJobsForWorkflowRun({
      owner, repo, run_id: run.id, filter: "latest", per_page: 100,
    });
    const job = jobs.data.jobs.find((j) => j.name === JOB_NAME);
    if (job && job.status === "completed" && (job.conclusion === "success" || RED.has(job.conclusion))) {
      // `success` here may be continue-on-error's mask, so a genuinely red
      // suite is told apart by its steps.
      const red = RED.has(job.conclusion) ||
        (job.steps || []).some((s) => RED.has(s.conclusion));
      return {
        verdict: red ? "failure" : "success",
        sha: run.head_sha,
        runId: run.id,
        url: job.html_url || run.html_url,
        completedAt: job.completed_at,
      };
    }
  }
  return null;
}

// Release advisory. A red latest verdict warns but does NOT block the release
// (owner decision 2026-12-10, #6631); no verdict (the job was cancelled or
// never ran in the recent window) warns and proceeds too, because the gate must
// not wait 15 minutes on a 10x-billed runner and the Linux preflight plus the
// darwin cross-build still run. Test (macOS) is NOT a job of the release
// workflows: it already ran on master's own commits, and re-running it here
// would triple the macOS bill for the same commits.
async function gateRelease({ github, core, context }) {
  const { owner, repo } = context.repo;
  const v = await latestMacosVerdict({ github, owner, repo });
  if (!v) {
    core.warning(`No completed Test (macOS) verdict in master's last ${MAX_RUNS} pr.yml runs; releasing on the Linux preflight and the darwin build.`);
    return;
  }
  const age = `${v.sha.slice(0, 10)} (${v.completedAt})`;
  if (v.verdict === "failure") {
    core.warning(`Latest Test (macOS) verdict on master is RED at ${age}: ${v.url} — advisory only for now (owner decision 2026-12-10, #6631); the release proceeds. Fix forward on master (fix-master) before the verdict matters again.`);
    return;
  }
  core.notice(`Latest Test (macOS) verdict on master is green at ${age}.`);
}

module.exports = { gateRelease, latestMacosVerdict, WORKFLOW, JOB_NAME };

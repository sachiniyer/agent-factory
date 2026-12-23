# Design: Agent handoff on a usage limit (#2013)

Status: **Accepted — D1/D2/D3 confirmed by Sachin 2026-07-18** · Author: Captain Claude · Issue: [#2013](https://github.com/sachiniyer/agent-factory/issues/2013) · Builds on: [#1146](https://github.com/sachiniyer/agent-factory/issues/1146)

> **Decisions confirmed 2026-07-18.** All three recommendations were accepted as
> written:
>
> - **D1 = prompted-first.** A detected limit surfaces a hand-off *action* the
>   user confirms. Automatic mode is a later, separately gated addition — **not
>   built now** (§2.2 phase 2 is deferred, and §10 PR 3 with it).
> - **D2 = mission + worktree.** The swapped-in agent inherits the same
>   worktree/branch plus a concise mission summary (goal · what's done · what's
>   next). No transcript replay.
> - **D3 = swap in place.** The running session's program changes in place; same
>   af session, same worktree, same branch.
>
> Implementation follows this document. Where the build revised a detail, the
> section says so inline.

## 0. Summary

When a session's agent hits its plan usage limit, af today **waits** (#1146).
#2013 asks for the other branch of that fork: **switch agents and keep going**.

The headline finding of this design pass is that handoff is far less new
machinery than the issue assumes, and far more of a *policy* problem than a
*mechanism* problem:

- Most of the **executor already exists**. `LocalBackend.Respawn`
  (`session/backend_local.go:575`) is guard-free by design — it was made so for
  the #1146 limit-retry path — and recomputes the whole program from the
  persisted `Instance.Program` on every attempt.

  > **Corrected during the build.** The first draft of this document claimed
  > `Respawn` alone would swap the agent "for free". It will not, and the way it
  > fails is silent. `Respawn` ends in `TmuxSession.Restore`, and `Restore`
  > against a session tmux still reports as live is a **pure logical rebind**
  > (`session/tmux/start.go:689`) that never re-execs the program — it only
  > re-arms a status monitor. A usage-limit-blocked agent *is* live, which is
  > precisely the case handoff exists for. So the naive implementation rewrites
  > `Instance.Program`, reports success, and leaves the old agent running.
  >
  > A handoff therefore needs its own runtime step (`SwapAgent`, §4.5): stop the
  > old agent and *confirm* it stopped, then launch the new one through the
  > **first-launch** path. Not the resume path either — that appends the
  > provider's "continue the most recent conversation here" flag, and the
  > incoming agent has no conversation in this worktree to continue.
- The **detector already exists** (`task/limit.go:150`), the **park state**
  already exists (`LiveLimitReached`, `session/liveness.go:54`), and the
  **scheduler that acts on it** already exists (`daemon/limitresume.go:84`).
- What does *not* exist, and what this design is mostly about: a per-agent
  notion of "is this agent limited right now" (§8), a durable record of who
  wrote what (§6), and a defensible answer to "when is it safe to fire" (§2).

Recommendations in one line each:

| # | Decision | Outcome |
|---|---|---|
| **D1** | Trigger (§2) | ✅ **Confirmed — prompted first**, automatic second and separately gated. Auto-handoff on today's detector is not safe. |
| **D2** | State transfer (§3) | ✅ **Confirmed — mission + worktree, never transcript.** Re-issue the mission to the new agent with an explicit continuation brief. |
| **D3** | Session identity (§4) | ✅ **Confirmed — swap in place.** A same-branch successor is *impossible* without destroying the original — verified, §4.2. |
| — | Agent matrix (§5) | Trigger on claude/codex only; target any configured agent; never target a known-limited one. |
| — | Attribution (§6) | Append-only handoff ledger on the tab, anchored to the HEAD SHA at swap time. |
| — | Surface (§7) | CLI verb is the primitive; TUI key + web action required by the parity gate. |

---

## 1. What already exists

Handoff should add one verb and one policy layer, not a subsystem. The
inventory:

| Capability | Where | Reusable for handoff? |
|---|---|---|
| Usage-limit detection | `task/limit.go:150` `builtinLimitMatchers` | Yes — but see §2.1 |
| Reset-time parsing | `task/limit.go:261` `Check() (hit, resetAt, hasResetTime, evidence)` | Yes, three-valued already |
| Park state | `LiveLimitReached` = 6, `session/liveness.go:54` | Yes |
| Park→act scheduler | `daemon/limitresume.go:84` `ResumeLimitedSessions` | Yes — handoff is a sibling action |
| Resume executor | `daemon/limit.go` `resumeFromLimitLockedOutcome` | Yes — same shape, different program |
| **Program swap** | `session/backend_local.go:575` `Respawn` + `tmux.SetProgram` | **Yes — this is the executor** |
| Prompt (re)delivery | `task/start.go:178` `StartAndSendPromptWithConversationCapture` | Yes |
| Stored mission | `Instance.Prompt`, persisted `session/storage_instance_data.go:369` | Yes — this is the anchor (§3) |
| Agent resolution | `Instance.ResolvedAgent()` `session/instance_accessors.go:464` | Yes — **mandatory**, see §5.3 |
| Per-agent limit state | — | **Missing** (§8) |
| Durable per-session history | — | **Missing** (§6) |

`Instance.Program` holds the bare enum name (`"claude"`), resolved at launch by
`config.ResolveProgram` (`config/config_types.go:727`). When this design was
written it was mutated in exactly two places, both pre-start
(`session/instance_factory.go:888`, `app/handle_input.go:202`), and **no RPC,
CLI verb, or API route touched it**. That missing write path was the whole of
the new mechanism — as built, the `HandoffSession` RPC is the post-start writer
(`session/handoff.go:516`, rolled back at :589 on a failed swap).

---

## 2. D1 — Trigger  ⚠️ LOAD-BEARING

**Options:** (a) automatic on `LimitReached`, (b) prompted — offer the user an
action, (c) both.

**Recommendation: (c), but strictly staged — ship (b) first, and gate (a)
behind its own config key with a tightened detection predicate.**

### 2.1 Why automatic-on-today's-detector is not safe

Detection is a per-agent regex over the ANSI-stripped pane capture
(`builtinLimitMatchers`, `task/limit.go:150`):

```go
// task/limit.go:93,106 — the patterns tolerate the banner wrapping across rows
claudeLimitDetect = regexp.MustCompile(`Claude[ \t\r]*\n?[ \t]*usage[ \t\r]*\n?[ \t]*limit[ \t\r]*\n?[ \t]*reached\.|You['’]ve[ \t\r]*\n?[ \t]*hit[ \t\r]*\n?[ \t]*your[ \t\r]*\n?[ \t]*[\w-]+[ \t\r]*\n?[ \t]*limit\b|Usage[ \t\r]*\n?[ \t]*limit[ \t\r]*\n?[ \t]*reached\b`)
codexLimitDetect  = regexp.MustCompile(`You['’]ve hit your usage limit`)
```

Since #4721 the built-ins are `lineAnchored` — the banner must *open* its line
(`task/limit.go:44`) — which retired the measured false positive this section
originally cited: the config examples in docs/usage-limits.md and
docs/configuration.md place the banner mid-line, so they no longer satisfy the
detector. What still satisfies it is a pane where the banner opens a line — a
transcript, a log, `git show` of an old run — including a pane that is merely
**displaying** such a file. And a `limit_patterns` override stays unanchored
(`task/limit.go:197`), because the user's own regex decides where it may match.

Under #1146 this false positive is nearly free: the session shows `[limit]` and
a resume is attempted. Under handoff the *same* false positive **switches which
agent is editing the user's code**. Same signal, categorically larger blast
radius. And the failure is self-referential: the session most likely to trip it
is one working on af's own usage-limit code.

It is a probe that cannot distinguish "the agent is stalled at this banner" from
"the agent is looking at this banner", yet answers anyway — and here the fake
answer authorizes an action on the user's branch.

Mitigations, in ascending order of cost:

1. **Idle-gated (already true).** Detection runs only in `resolveIdleLiveness`
   (`daemon/limit.go:46`), so a working agent is never sampled. Necessary, not
   sufficient — an agent that just printed the doc and returned to prompt is idle.
2. **Tail-anchored.** Require the banner in the last N lines of the capture: a
   stalled agent's banner *is* the last output. Cheap, and kills the
   documentation case outright. **Recommended as part of the auto path.**
3. **Stability-gated.** Require the banner to persist across ≥2 consecutive
   polls with unchanged pane content. Cheap, composes with (2).
4. **Confirmed by the agent-server.** The real fix, and the same shape as
   [#2070](https://github.com/sachiniyer/agent-factory/issues/2070) (submit
   should be *reported*, not inferred from pixels). Out of scope here; worth
   noting that both issues want the same thing.

### 2.2 Recommended staging

- **Phase 1 — prompted.** A limit-blocked session gains a handoff action
  alongside the existing `c` retry. The user chooses; no predicate risk. This is
  also the primitive that the auto path calls, so it is not throwaway work.
- **Phase 2 — automatic.** New key `limit_action = "wait" | "handoff"`
  (default `"wait"` = today's behavior), *plus* mitigations (2)+(3). Auto-handoff
  additionally refuses when the session has no stored prompt (§3.3).

Keeping `limit_action` separate from `limit_auto_resume` matters: they answer
different questions (*what* to do vs *whether* to do it unattended), and
collapsing them would make "wait, but only when I'm watching" unexpressible.

---

## 3. D2 — State transfer  ⚠️ LOAD-BEARING

**Options:** (a) branch/worktree + a summary, (b) replay the conversation,
(c) branch + handoff prompt.

**Recommendation: (a)+(c) — transfer the *mission* and the *worktree*. Never
attempt the transcript.**

### 3.1 Option (b) is not merely hard — the repo already rules it out

af has two tiers of conversation resume, and both are agent-private:

- **Tier 1, resume-latest** — all seven agents, keyed to **cwd**
  (`session/tmux/resume.go:55`): `claude --continue`, `codex resume --last`,
  `aider --restore-chat-history`, `gemini --resume latest`,
  `amp threads continue --last`, `opencode --continue`, `devin --continue`.
- **Tier 2, resume-this-exact-conversation** — claude/codex/amp only
  (`session/tmux/resume.go:237`), which **explicitly refuses a cross-agent
  request**:

```go
// session/tmux/resume.go:244
if agentIdx < 0 || agent == "" || recordedAgent != agent {
    return program, false
}
```

There is no import path between providers: each stores its transcript in its own
format, in its own location, readable only by its own CLI. Option (b) is not a
budget question.

### 3.2 What actually transfers

Three things, and they cover more than "replay" would:

1. **The worktree** — every file the previous agent wrote, *including uncommitted
   work*. This is the substantive state, and under D3-swap it transfers by not
   moving at all.
2. **The mission** — `Instance.Prompt` (`session/instance.go:679`, persisted
   `session/storage_instance_data.go:369`). For task-driven sessions this is
   the stored task prompt; #1146 already re-sends exactly this on resume.
3. **The visible history** — `git log` and `git diff` on the branch. The new
   agent reads these itself; af should point at them rather than summarize them.

"Continue" concretely means: same worktree, same branch, agent process replaced,
and this delivered as the first prompt:

```
You are continuing work already in progress in this worktree.

A previous agent (codex) was working on it and stopped because it hit its
provider usage limit. Its conversation is not available to you.

The original goal:
<Instance.Prompt>

Work already done on this branch (siyer/fix-auth):
  4 commits since master, plus uncommitted changes in the working tree.
  Review them before you start:  git log master..HEAD  ·  git diff master...HEAD

Continue from that state. Do not start over, and do not revert work you did
not write.
```

Note what af does *not* do: it does not summarize the previous agent's work.
Any summary af writes is af's inference about work it did not do, presented to
the new agent as fact — a fabricated intermediate. The diff is the ground truth
and the new agent can read it.

### 3.3 The honest limitation, and where it bites

#1146 already concedes that even a *same-agent* resume loses context when there
is no stored prompt — it sends a bare `"continue"` (`daemon/limit.go:903-906`,
`docs/usage-limits.md:761`).

Handoff makes this decisive rather than merely lossy. A *fresh* agent sent
`"continue"` on a strange worktree has nothing at all — no transcript, no
mission, no idea what "continue" refers to.

**Therefore: a session with no stored prompt has no sound automatic handoff.**
The recommendation:

| Session kind | `Instance.Prompt` | Automatic handoff | Prompted handoff |
|---|---|---|---|
| Task-driven (cron/watch) | stored task prompt | **yes** | yes |
| Created with `--prompt` | present | **yes** | yes |
| Bare interactive | empty | **no — refuse** | yes, user supplies the brief |

Refusing is the honest outcome, not a gap: the alternative is dispatching an
agent onto someone's branch with no instructions. In the prompted path the user
can supply the brief inline (`--brief`), which is strictly better information
than anything af could synthesize.

### 3.4 Addendum (#4367): the same-agent account boundary copies the transcript

D2's "never transcript" rule is about **providers**: claude cannot read a codex
rollout. A same-agent **account** handoff crosses a different boundary. The
format stays the same, and only the provider home changes: each account
relocates `CLAUDE_CONFIG_DIR` or `CODEX_HOME`, so the new account starts with
none of the old account's history. There, af deliberately copies the
provider's own conversation file:

| Provider | What is copied, relative to both homes | Replacement launch |
|---|---|---|
| claude | `projects/<project>/<id>.jsonl`, plus the `<id>/` per-session directory when possible | `claude --resume <id>` |
| codex | `sessions/YYYY/MM/DD/rollout-…-<id>.jsonl` | `codex resume <id>` |

Both were measured to resume under the other account's real credentials, and
both keep the same id and append to the same file. Both CLIs fail loudly when
the id is missing, so a failed copy never turns into a silent fresh session.
The copy runs after the outgoing runtime stops, because transcripts are
appended while the agent runs, and before the identity checkpoint. It only
adds to the new account's home, never changes the previous account's, and
never touches a credential file. Symlinks are never followed below either
home. Both formats are append-only, so the copy always keeps the longer
version when one is a prefix of the other, and refuses when neither is.

If the copy cannot be made, the replacement starts fresh, and the brief says
that af tried to carry the conversation and why it could not. The same fallback
applies when the recorded id is no longer the newest conversation in the
worktree (after a Claude `/clear` or `/resume` its `SessionStart` hook did
not report, or a Codex `/new` that af's follow loop did not record), and when
a replacement already launched on
the carried id had to be launched again. The copy stays in the new account's
home, where the provider replays it under that account. A cross-agent
handoff never copies anything, and gemini, which records no conversation id,
keeps the fresh start with a brief. The pending swap record stores the carried
id separately from a freshly injected one (`carried_conversation_id` beside
`conversation_id`). A daemon restart therefore plans a resume plus an
idempotent re-copy, rather than injecting the carried id as a new session.

---

## 4. D3 — Session identity  ⚠️ LOAD-BEARING

**Options:** (A) swap the program in place, (B) successor session + archive the
original, (C) successor on the *same* branch.

**Recommendation: (A) swap in place.**

### 4.1 Sachin's manual pattern, and why it does not generalize

The observed manual workaround was: create a claude successor pointed at the old
session's branch and mission, then archive the original. That is strong evidence
the *workflow* is right. It is not evidence that *successor* is the right
product shape — it was the only move available without an in-product mechanism.

### 4.2 Option (C) is impossible — verified

Git refuses to check out a branch that another worktree already holds:

```
$ git worktree add ../wt2 feature
fatal: 'feature' is already used by worktree at '.../wt1'
```

And **archiving does not release it.** af's archive moves the worktree rather
than removing it (`teardownArchive` → `MoveWorktree`,
`session/git/worktree_archive.go:412`), so the branch stays checked out at the
archive location:

```
$ mv wt-live archived-wt && git worktree repair archived-wt
$ git worktree add ../wt-successor feature
fatal: 'feature' is already used by worktree at '.../archived-wt'
```

Only `kill` frees the branch, and kill deletes the worktree and prunes the branch
(`session/git/worktree_ops.go:660`). So option (C) requires **destroying the
original to hand off from it** — which forfeits both restorability and the
attribution the issue asks for. Rejected on evidence.

There is a further blocker: branch names are *derived from the session title*
(`git.NewGitWorktree`, `session/git/worktree.go:393`) and cannot be supplied. A
successor with a different title gets a different branch by construction.

### 4.3 Option (B) — successor on a forked branch — is viable but worse

Archive the original (which commits its WIP as `af: pre-archive snapshot`,
`session/git/worktree_push.go:11`), then create a successor branching from that
tip. This sidesteps §4.2 and gives per-agent attribution structurally: one
branch per agent.

Costs: the work is split across two branches and two sessions, so the PR story
fragments; the sequence is multi-step and non-atomic, and a failure between
steps strands the work; the task binding breaks mid-run for cron/watch sessions;
and the original agent's conversation is stranded in the archived worktree
(§4.4).

### 4.4 Why (A) wins

1. **It is the only option that keeps uncommitted work in place** without a
   commit-and-fork dance.
2. **Most of the mechanism already exists** — `SetProgram` is documented as
   mutable-after-creation (`session/tmux/program.go:10-14`), and the launch path
   recomputes everything from `Instance.Program`. What had to be added is the
   teardown-then-first-launch step in §4.5, not a new lifecycle.
3. **Handoff becomes reversible.** Because every agent's resume is keyed to the
   *cwd*, one worktree accumulates N private per-agent transcripts. Keep the
   worktree and codex's thread survives the handoff — when its limit resets,
   handing back re-enters codex's own conversation via
   `ResumeProgramWithConversationID`. A successor with a new worktree strands it.
4. **It preserves every association**: task binding, tabs, session id,
   branch. Nothing downstream has to learn that a session can have a predecessor.

Cost of (A), stated plainly: `Instance.Program` becomes time-varying, so "which
agent is this session?" is no longer a constant. That is exactly what §6's
ledger is for — and any consumer that needs the *live* answer must already call
`ResolvedAgent()`, not read the field (§5.3).

---

### 4.5 The runtime step, as built

`Backend.SwapAgent` (`session/backend_local.go`) is the runtime half, and its
ordering is the correctness argument:

1. **Close the agent pane and wait for its process to exit.** Until the old agent
   is gone there is nothing to replace it with, and the wait is the #802 ordering
   that keeps its final writes from racing the new agent's first ones in the same
   worktree.
2. **Then launch the new program through the first-launch path**
   (`prepareLaunchConversation` + `Start`), never the resume path.

**A teardown whose outcome tmux could not confirm aborts the swap.** This is the
one place the honest answer costs something: refusing leaves the session on its
old agent, still blocked, and the user has to retry. Proceeding on an
unconfirmed teardown risks two agents writing the same worktree at once, which
is unrecoverable in a way a retry is not. This is the three-valued discipline
the repo already applies to teardown state (`PaneStateUnknown`), and handoff is
exactly the kind of caller that must not collapse unknown into "it's gone".

The record is rolled back if the runtime swap fails: a session whose
`Instance.Program` says `claude` while its pane runs `codex` would mis-resolve
every later respawn, readiness heuristic, and same-agent check. If the swap
succeeds but the mission delivery fails, the swap **stands** and the error says
so — the new agent genuinely is the one running, and pretending otherwise to
make the error tidier would strand the record.

The worktree is never cleaned up on failure, unlike the first-launch path this
otherwise mirrors: on a create, a failed start means the workspace holds nothing
worth keeping; here it holds everything the outgoing agent did.

### 4.6 Mission delivery is a verdict, not a bool (#4429)

The §4.5 failure paragraph says a failed delivery leaves the swap standing — but
"failed" was doing too much work. Prompt submission has **three** honest
outcomes, and `daemon/handoff_delivery.go` records the attempt's verdict
durably as `pending_handoff_delivery_status`. Before the composer is touched,
and only once readiness has proved the incoming runtime, it writes
`could-not-confirm` as an attempt marker, so a crash mid-submit can never
reload permission to send again. A crash inside the readiness wait reloads
the verdict that admitted the attempt instead:

| Verdict | Meaning | Who resolves it |
|---|---|---|
| `PromptDelivered` | submission confirmed | settles itself |
| `PromptNotDelivered` | positive, mission-scoped evidence the prompt never landed (e.g. composer still held it) | **automatic** retry — the only verdict the recovery loop may resend |
| `PromptSentUnverified` / `PromptCouldNotConfirm` | the paste may have landed; submit could not be confirmed | **the operator**, explicitly |

`sent-unverified` is not an error to retry or a failure to tear down — it is an
ambiguity, and the two branches of the ambiguity need opposite responses:
resend if the mission is sitting in the composer, stand down if it is already
executing. Collapsing it into failure double-delivers; collapsing it into
success strands a mission that never landed. So the exact rendered mission
stays pinned in `pending_handoff_mission` until a positive verdict or an
operator decision retires it. The same treatment covers the manual
account-swap mission, which has the identical wedge shape.

**The replacement fence settles on liveness, not on the send.** `OpReplacing`
exists to stop a half-completed swap being treated as complete. Once the
incoming runtime is proven live and answering, the swap *is* complete — the
unresolved question is whether its first prompt landed, which is a property of
the mission record, not of the swap. So an ambiguous verdict commits the fence
while the mission stays pending, and a crash-restart no longer reconstructs it:
`session/instance_data.go` rebuilds `OpReplacing` only for
`PromptNotDelivered` (automatic retry owns the row) and `PromptDelivered` (the
recovery loop retires the mission without a resend). That recovery settle
keeps a Lost or Dead row's liveness: it drops the fence without claiming a
runtime that restore still owns. `startup_state_unknown` clears the same way: through an operation
that actually confirmed the runtime, not through the passage of time. This is
what un-wedges the #4429 state: the row stops being inert the moment the
runtime answers, with the pending mission still advertised and resolvable.

**The exit is a verb, and it has two halves.** After inspecting the pane:

- **Resend** — `af sessions retry-limit <title>`, the TUI `c` key, the web
  Retry action. Retries the pending mission in place, with the send path's
  readiness wait as the gate. A positive observation after submit can upgrade
  the ambiguous verdict to delivered. On a `startup_state_unknown` row the
  daemon probes the pane first: the flag lowered the row's `started` bit, and
  the local backend neither captures nor sends without it. A pane that answers
  gets its binding back before readiness runs; one that does not answer
  refuses the retry and leaves the row untouched.
- **Mark delivered** — `af sessions retry-limit <title> --delivered`, the
  picker's second choice under `c`, the web **Mark delivered** action. The
  operator attests the mission already landed; the daemon probes that a
  runtime answers at the binding (a dead or lost row is refused — restore owns
  those), then clears the mission and settles the leftover state **without
  sending anything**.

**What the settled fence stopped carrying.** `OpReplacing` was doing two jobs
beyond the swap itself, and settling it on liveness dropped both, so they are
now carried by the obligation they are actually about (#4528):

- An idle incoming pane is not a finished task run while its mission is owed.
  That edge is what hands a task session to its `on_complete` policy, so the
  run marker now stays set until the mission is resolved — otherwise an
  unresolved handoff could be archived or killed by policy. The held edge is
  recorded durably (`task_run_idle_edge_held`), because Mark delivered leaves
  the pane exactly as idle as it was and no fresh edge would ever arrive: the
  first idle poll after the mission is retired ends the run in its place. A
  resend drops the held edge instead — the resent turn ends the run on its own
  idle edge.
- A second handoff may not start while the first one's mission is unresolved.
  `SetPendingHandoffMission` would overwrite the mission and its verdict, and
  nothing else records that obligation, so `ValidateRuntimeAction` refuses the
  handoff and names the verbs that resolve it.

The attest-without-resend half is a separate RPC (`ConfirmHandoffDelivery`)
rather than a flag on `ResumeFromLimit` on purpose: a daemon that predates the
verb must refuse loudly, where a flag it ignored would silently resend the very
prompt that may already be executing.

## 5. Agent matrix

### 5.1 Who can trigger a handoff

Only **claude** and **codex** — as of this design, the only agents with limit
detection (`task/limit.go`), because they are the only plan-metered ones with a
parseable reset window. (#2411 later added **devin** as a *detect-only* matcher —
badge + manual retry, no reset time — so a limited devin session can now trigger a
handoff too.) gemini/aider/amp/opencode are API-key-metered; a "limit" there is a
transient 429 the CLI already retries (`docs/usage-limits.md`). Unchanged
by this design.

### 5.2 Who can receive one

**Any configured agent**, subject to three gates:

1. **Explicit ordering, not "any available".** `handoff_order = ["claude", "gemini"]`,
   default empty (= feature off). Nondeterministic selection of who edits a
   user's code is precisely what the issue's opt-in requirement guards against.
2. **Never a known-limited agent** (§8).
3. **Never the outgoing agent itself.**

No pair is prohibited. Handing claude→codex and codex→claude are both fine; the
constraint is availability, not compatibility.

Two properties worth setting expectations on rather than blocking:

- **Approval policy belongs to the target agent.** A handoff starts the target's
  resolved command and configuration; it does not carry approval settings from
  the outgoing agent.
- **`--here` sessions** attach to the repo's own working tree
  (`session/instance_factory.go:131`). Swap-in-place works fine for them; nothing
  special is needed. (Archive is what `--here` cannot do — another cost of D3-B.)

### 5.3 Mandatory: resolve through `ResolvedAgent()`

`program_overrides` can point an agent name at an arbitrary command, so the enum
an instance was created with and the program that actually runs diverge. The
codebase states the rule outright:

```go
// session/tmux/resume.go:580-584
// Every agent-specific spawn/restore behavior (flag injection, readiness
// heuristics, trust-prompt handling) must key off THIS — what will actually
// run — never off the config-name enum an instance was created with
```

Handoff adds two more agent-keyed behaviors (target selection, limit-registry
keying) and both must obey it. Keying off `Instance.Program` would pick a
fallback that isn't what runs.

> **Corrected during the build — this section was half right.** The rule above
> is correct for *behavioral* decisions (flag injection, readiness), and wrong
> when applied unchanged to **identity**. `ResolvedAgent()` answers "which
> binary is running" and returns `""` when it cannot tell — and
> `configuration.md` documents that a wrapper script not named after its agent
> is exactly that case, by design.
>
> Handoff then used `""` as an *answer*. Driving the real TUI showed what that
> produces: for a session running claude through `~/bin/my-claude-wrapper`, the
> picker offered **claude** as a handoff target and the same-agent guard passed
> it — a self-handoff that stops a working agent and restarts it with no
> conversation. The empty answer authorized the destructive path instead of
> blocking it — a probe that cannot know, answering anyway.
>
> Identity now resolves through `Instance.CurrentAgentName()`, which prefers the
> running command when identifiable, then the captured conversation, then the
> configured enum, and reserves `""` for genuinely unknowable. The picker, the
> guard, the confirmation copy, and the ledger all read it, so they cannot
> disagree about who is being replaced — they previously used three different
> sources. `ResolvedAgent()` keeps its original meaning for the behavioral
> decisions above, unchanged.

Also: `SupportedPrograms` (`session/tmux/session.go:33`) is **positionally
load-bearing** — `app/handle_overlay.go:32` indexes it by overlay row. Any
agent-picker reuse must not reorder it.

---

## 6. Attribution

The issue is firm here: *"the PR must say so — otherwise a reviewer trusts a diff
with two authors' assumptions blended."* Agreed, and it is the requirement most
at risk of being satisfied with a cosmetic label.

**af cannot inject commit trailers.** The agent authors the commits; af creates
exactly one commit ever (the pre-archive WIP snapshot,
`session/git/worktree_push.go:11`) and writes no trailers anywhere. Any claim
that af "marks the commits" would be false.

**What af can do is make the boundary exact.** Record the HEAD SHA at the moment
of the swap. Then "codex wrote everything up to `abc1234`, claude wrote
everything after" is not a claim — it is a `git log` range a reviewer can verify.

Proposed shape, following the additive/rollforward precedent of `TaskID`
(`session/storage_instance_data.go:41`) and `AgentConversationData`
(`session/conversation.go:35`):

```go
// Append-only. One entry per handoff.
type AgentHandoff struct {
    From       AgentConversationData `json:"from"`        // outgoing agent + its conversation id
    To         string                `json:"to"`          // incoming agent
    At         time.Time             `json:"at"`
    HeadSHA    string                `json:"head_sha"`    // the attribution boundary
    Reason     string                `json:"reason"`      // "usage limit" | "manual"
    Automatic  bool                  `json:"automatic"`
}
```

stored as `Tab.Handoffs []AgentHandoff`.

This one structure discharges three requirements at once:

- **Attribution** — exact commit ranges per agent, plus the automatic/manual
  distinction so a reviewer knows whether a human chose this.
- **Hand-back** — it preserves the outgoing `AgentConversationData`, which a
  swap would otherwise destroy. `Tab.Conversation` is a **single slot**
  (`session/tab.go:288`): the incoming agent's capture overwrites the
  outgoing agent's id. Without this list, handing back to codex could only reach
  its Tier-1 latest-in-cwd behavior instead of its exact thread.
- **Loop detection** — the history makes "this session has bounced between two
  limited agents three times" directly answerable (§8).

Surfaces as built: the full ledger in `af sessions get --json` (each tab
serializes its `Handoffs` list through `InstanceData`, `session/tab.go:299`), and
the ordinary `session.updated` event for live clients — a swap republishes the
session rather than minting a dedicated `session.handoff` type; the event enum
(`agentproto/message.go`) still carries only created/updated/killed/archived/
restored, and `daemon/handoff_event_test.go` asserts `EventSessionUpdated`. No
`[handoff]`-style sidebar or web badge was added; the `[limit]` marker
(`ui/tree/render.go:127`) remains the precedent if one is ever needed. The event
plane is **not** storage — it is drained, not retained — so the persisted ledger
is the record of truth.

---

## 7. UX surface

**The parity gate decides this, not taste.** `parity/inventory.json` is a
checked-in capability table and `parity_test.go` derives real surfaces from the
cobra tree, route catalog, TUI binding table, and web RPC call sites — **the
build fails when a surface grows a capability with no entry**. Adding handoff
forces a recorded answer for CLI, TUI, and web.

Recommended:

- **CLI — the primitive.** `af sessions handoff <title> --to <agent> [--brief <text>]`,
  in a new `api/sessions_handoff.go` (the 1000-line file lint makes appending to
  `api/sessions.go` the wrong move). Registration mirrors
  `api/sessions_sendprompt.go`.
- **Daemon — one RPC.** `HandoffSession` next to `SendPrompt`
  (`daemon/httproutes.go:252`, `daemon/control_server_session_ops.go:44`), resolving the
  target via `Manager.resolveActionSession` (`daemon/manager_sessions_resolve.go`)
  and taking the existing per-session op-lock. The daemon stays sole writer
  (#960).
- **TUI — a key plus the existing picker.** The agent picker at session-create
  (`overlay.NewSelectionOverlay`, `app/handle_input.go:360`) is reusable
  verbatim; add `stateSelectHandoffAgent` beside `stateSelectProgram`. Confirm
  via `confirmAction` (the `handleArchive` template,
  `app/handle_actions.go:471`). New `KeyName` entries **append** — the block is
  iota-based (`keys/keys.go:123-125`).
- **Web — required, not optional.** The agent `<select>` in `newSessionModal`
  (`web/src/modals.ts:183`) is directly reusable. Note this is exactly the gap
  [#1934](https://github.com/sachiniyer/agent-factory/issues/1934) already
  reports: the web renders `Limit reached` with *no way out*. Shipping handoff
  TUI-only would reproduce that bug one level down. Remember `web/dist/` is
  committed — a web change is a two-part commit including `make web-build`.
- **Agent-facing docs.** `session/systemprompt.go:16` `afUsageReference` is the
  hand-written command list taught to every agent; a new verb must be added there
  or agents won't know it exists.

---

## 8. Loop guard, and the missing per-agent limit registry

The issue asks that af stop rather than round-robin when everything is limited.
Delivering that needs something af does not have.

**Limit state today is strictly per-session.** There is no agent-keyed limit
state anywhere — `limitResumeStates` is keyed by daemon instance key
(`daemon/manager.go:512`), and the detector's agent identity is discarded
immediately after `Check`, leaving only a bool and a timestamp on the instance.

But **a plan limit is a property of the account, not the session**. Two codex
sessions on one account hit the same wall; today they discover it independently,
park independently, and each schedules its own resume. For handoff this is not
merely redundant — it is wrong: the fallback picker would happily hand a session
to an agent that another session discovered was walled thirty seconds ago.

Proposal: a daemon-held `map[agent]limitFact{resetAt, observedAt, sourceSession}`,
populated by the existing detector. Small, and it improves #1146 independently
(a session need not rediscover a known-exhausted plan).

**Three-valued, per the repo's standing discipline** — and the third value is
load-bearing here:

| State | Meaning | Handoff treatment |
|---|---|---|
| `limited` | detected, reset time known or not | Skip. |
| `available` | ran recently without a limit banner | Eligible. |
| `unknown` | never observed, or **no detector for this agent** | **Eligible, but never reported as verified-available.** |

gemini/aider/amp/opencode are permanently `unknown` — af has no detector for
them (§5.1). The trap to avoid is rendering `unknown` as `available` and
claiming an agent is fine when af cannot know. Try it and observe; do not
assert it.

Consequently **"all agents limited" must require all to be *known* limited.**
`unknown` agents get tried first. Loop guard: stop after one full pass of
`handoff_order` with no non-limited candidate, report `all agents rate-limited`
as a real reported state, and leave the session parked so the #1146 wait path
still applies. The §6 ledger bounds ping-ponging.

---

## 9. Config

All keys global-only (`config/inrepo.go:107`) — they configure the daemon, and a
cloned repo must not be able to flip who edits your code. Adding each requires
the four coordinated edits enforced by `config/manifest.go` tests: field,
default, manifest entry, settable spec.

```toml
handoff_order = []            # ordered fallbacks; EMPTY = feature off (default)
limit_action  = "wait"        # "wait" (default, today) | "handoff"
handoff_brief = ""            # optional extra context appended to every brief
```

Default-off is non-negotiable per the issue. `handoff_order = []` as the off
switch means the feature cannot engage without the user naming who is allowed to
touch their branch — the opt-in and the policy are the same knob, which is one
fewer way to be half-configured.

---

## 10. Build plan

Serialized; each PR independently useful and independently revertable.

**Revised after the D1 decision.** With automatic mode deferred, the per-agent
limit registry (PR 1 below) is no longer on the critical path — it exists to make
*machine* target-selection safe, and in the prompted path a human selects the
target. It moves to the deferred set with the auto trigger.

| PR | Scope | Status |
|---|---|---|
| **1** | `Instance.Program` write path + `AgentHandoff` ledger (§6) + mission builder (§3.2) + `HandoffSession` RPC + CLI verb + TUI action + parity entries + docs | **built — this PR** |
| 2 | Web action (§7) — also closes the #1934 dead-end. `make web-build`. | **built — #2508** |
| 3 | Automatic trigger: `limit_action`, tail-anchoring + stability gate (§2.1), no-stored-prompt refusal (§3.3), per-agent limit registry (§8), loop guard | deferred |

The prompted feature is small enough to land coherently in one PR — splitting the
RPC from its only two callers would ship a verb no surface can reach, and the
parity gate (§7) would fail on the intermediate state anyway. The automatic
trigger stays separate and separately revertable: it is the only part that acts
without a human in the loop.

---

## 11. Decisions (resolved 2026-07-18)

1. **D1 — prompted-first. ✅ Confirmed.** A detected limit surfaces an action the
   user confirms. Automatic mode is deferred to a later, separately gated
   change; the §2.1 detector hardening (tail-anchoring, stability gate) is a
   prerequisite for it and is *not* needed for the prompted path, because a
   human is the gate.
2. **D2 — mission + worktree. ✅ Confirmed.** No transcript replay. The mission
   summary is goal · what's done · what's next (§3.2).
3. **D3 — swap in place. ✅ Confirmed**, over successor+archive, on the §4.2
   evidence that a same-branch successor cannot exist while the original does.
4. **Naming** — `af sessions handoff <title> --to <agent>` and the TUI `F` key,
   as built. (`H`, the obvious mnemonic, is deliberately left unbound: it was the
   pre-ergonomics hooks-editor key, and binding it to a different action would
   convert stale muscle memory into an unintended swap — `keys/keys.go`.)
5. **Agent restrictions** — none. Any supported agent may be a target; the only
   refusals are structural (§5.2, and see the note there on what is *warned*
   rather than refused).

Deferred, tracked but not built here: the automatic trigger (§2.2 phase 2), the
per-agent limit registry (§8), and the loop guard that depends on it. The
prompted path needs none of them — a human picks the target, so there is no
selection to make safe and no round-robin to bound.

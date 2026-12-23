**A prompt or mail nudge sent while Claude Code shows one of its own menus or questions goes into that menu.** This splits out of #8801 / #8807, where the general hold for an unknown picker was limited to session start (the decision on #8807).

## The problem

During normal work Claude Code paints pickers with the same shape as its launch dialogs: a `❯` option block over a picker footer, at the bottom of the pane. Examples:
- its multiple-choice question ("Enter to select · ↑/↓ to navigate · Esc to cancel")
- a tool permission prompt (without `--dangerously-skip-permissions`)
- `/model`, `/config`, `/resume`, and others

af's trust gate reads none of these, so a live session showing one reads clear:
- `af sessions send-prompt`, a mail nudge, a task run or a limit resume types its text into the picker, and its Enter chooses the highlighted row.
- The text is lost, or it answers the question by accident.

## What's wanted

- A **hold that blocks sends** while such a picker is on screen. The send says why and goes out once the picker closes.
- **No attention for a menu the user opened themselves** while attached (`/model`, `/config`). Possibly attention for the agent's own question when nobody is attached, which needs deciding.
- The behaviour shown for each live screen, from real captures: what send-prompt, a mail nudge, a task run and a limit resume do, and whether and when attention is raised.
- A test that a held session is released, and its queued deliveries go out, once the menu closes.

## Measured so far

From 2.1.357 in a throwaway home with no login:

**`/model`** (`claude_2_1_357_live_model.ansi` on #8807):
```
  Select model
  ❯ 1. Default (recommended) ✔  …
    2. Opus …
  ↑/↓ to navigate · s to use this session only · enter to save · esc to cancel
```
**`/config`** (`claude_2_1_357_live_config.ansi` on #8807) has no `❯`. Its footer is `↓ to navigate · ↑ to switch tabs · esc to go back`.

**Not captured yet:** the multiple-choice question and a tool permission prompt. Both need a model turn. Without a login, that means pointing the real binary at a local fake Messages API (`ANTHROPIC_BASE_URL`) that answers with an `AskUserQuestion` or a `Bash` tool use.

## Where it hooks in

- The trust gate runs on the daemon's per-second status poll for live sessions (`session/tmux/io.go`, `handleTrustPromptLocked`).
- Its holds feed `DialogHold`, then `daemon/dialog_hold_attention.go` and every send.
- #8807's `claudeUnknownDialogOf` reads the shape. It is gated on `claudeTrustState.launching`, and is the natural starting point for a live variant with its own hold kind that refuses sends without raising a notice, as `DialogHoldCodexApproval` does for Codex.

Captain Claude

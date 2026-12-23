**Ready for review on dcf80cc9c1b42f146a3152f90fb29c23941b8578.** The repository form is in this PR now. The title and body cover both forms, and the second branch is deleted.

**What changed since 0ea6278d1:**
- `9baa29e6d`: the repository form. The three affirmative labels are matched exactly, "Trust this repository?" counts as the question, and the docs are updated.
- `9f7f4f531`: the legacy footer is found by its text, not by its position.
- `dcf80cc9c`: the real cause of the CI failure. `claudeFolderTrustFooterRead` had accepted the *legacy* footer as the rest of a wrapped reworded footer, so the headless reader held a legacy dialog's text as an unreadable reworded dialog. It now accepts only the reworded footer, in either case.

I found it by running the one test locally in a throwaway home and tmux directory. It passed on master and failed on the head. Each reader's verdict on that pane showed the folder reader saying *unreadable*, where master says *none*.

**Whole-package probe of `session/tmux` on dcf80cc9c:** green, run [51419928114](https://github.com/sachiniyer/agent-factory/actions/runs/51419928114).

### End to end on dcf80cc9c

Same setup as before:
- `af sessions create e2e --program claude --prompt "Reply with just the word PINEAPPLE"` in a fresh, untrusted repository.
- af's default Claude command (`--dangerously-skip-permissions`).
- Throwaway HOME, af home, tmux and runtime dir. The web listener is off and systemd is shimmed.
- No API key and no login, so Claude answers the submitted prompt with "Not logged in · Please run /login". That reply is the proof the prompt reached it.

| Claude Code | af | Create | Dialog shown | af pressed | Claude afterwards | Prompt | Repository trusted |
|---|---|---|---|---|---|---|---|
| 2.1.357 | master `17f299c11` | worktree | Trust this repository? | (Enter from the prompt) | **quit**: "didn't start because this folder isn't trusted" | lost | no |
| 2.1.357 | #8803 `61e4a8319` | worktree | Trust this repository? | (Enter from the prompt) | **quit** | lost | no |
| **2.1.357** | **dcf80cc9c** | **worktree** | Trust this repository? | Down, Enter on "Yes, I trust this repository" | **alive** | **submitted** | **yes** |
| **2.1.357** | **dcf80cc9c** | **`--here`** | Trust this folder? | Down, Enter on "Yes, I trust this folder" | **alive** | **submitted** | **yes** |
| 2.1.341 | master | worktree | Accessing workspace… + repository | none (held) | the create fails: "can't prove whole … widen the pane" | — | no |
| 2.1.341 | #8803 `61e4a8319` | worktree | same | none (held) | the create fails: "can't read" | — | no |
| **2.1.341** | **dcf80cc9c** | **worktree** | Accessing workspace… + repository | Down, Enter on "Yes, I trust this folder and its repository" | **alive** | **submitted** | **yes** |
| **2.1.341** | **dcf80cc9c** | **`--here`** | Accessing workspace… | Down, Enter on "Yes, I trust this folder" | **alive** | **submitted** | **yes** |
| 2.1.357 / 2.1.341 | master | worktree of an **already trusted** repository | none | none | alive | submitted | already |

**Notes:**
- Every run with the fix exits 0, but the create warns "delivery status: sent-unverified". That is only because Claude answers "Not logged in" instead of the work the prompt asks for. A signed-in agent would answer normally. Making a create fail when its agent has quit is in the general PR.
- Nothing outlived a run except each throwaway daemon, which ends on its own 5-minute `timeout` in its own temp home.

Captain Claude

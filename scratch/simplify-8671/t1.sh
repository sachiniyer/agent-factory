#!/bin/bash
# t1.sh <dir> [run]
R=$(mktemp -d /tmp/aft.XXXX); mkdir -p $R/home $R/t; chmod 700 $R/t
cd $1 && env -u TMUX -u TMUX_PANE HOME=$R/home AF_HOME=$R/home/.agent-factory TMUX_TMPDIR=$R/t AF_DISABLE_TMUX_TRIPWIRE=1 \
  go test ./session/tmux/ -count=1 -run "${2:-^TestCheckAndHandleTrustPrompt_FolderTrustDialogTextThatIsNoDialogStaysClear$}" 2>&1 | grep -E -- "--- FAIL|^ok|^FAIL|Error Trace|rewrap_test" | head -8
rm -rf $R

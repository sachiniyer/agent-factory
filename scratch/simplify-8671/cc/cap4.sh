#!/bin/bash
# cap2.sh <version> <outname> <W> <H> [down]
S=/tmp/claude-0/-root--af-sessions-simplify-8671-4G0Obl-workspace-simplify-8671/13320412-c526-4ef7-ac5a-7d1b7c5dc84e/scratchpad/cc; SD=/tmp/afcc.xHje
v=$1; out=$2; W=$3; H=$4; down=${5:-}
H_DIR=$(mktemp -d "$S/home.XXXX"); MAIN=$SD/work-repositories/team-platform-infrastructure/services/agent-factory-integration-checkout-with-a-long-name/repo; REPO=$SD/work-repositories/team-platform-infrastructure/services/agent-factory-integration-checkout-with-a-long-name/proj; rm -rf "$SD/work-repositories"; mkdir -p "$MAIN"
git -C "$MAIN" init -q && git -C "$MAIN" -c user.email=a@b -c user.name=a commit -q --allow-empty -m init && git -C "$MAIN" worktree add -q -b wt "$REPO"
echo '{"hasCompletedOnboarding":true,"theme":"dark"}' > "$H_DIR/.claude.json"
sock="$SD/s-$out"
env -u TMUX -u TMUX_PANE tmux -S "$sock" -f /dev/null new-session -d -x "$W" -y "$H" -c "$REPO"   "env -i PATH=/usr/bin:/bin HOME=$H_DIR XDG_CONFIG_HOME=$H_DIR/.config DISABLE_AUTOUPDATER=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 TERM=xterm-256color ANTHROPIC_API_KEY=sk-ant-dummy-0000000000000000 $S/bin-$v/package/claude"
sleep 9
if [ -n "$down" ]; then env -u TMUX tmux -S "$sock" send-keys -t 0 Down; sleep 2; fi
env -u TMUX tmux -S "$sock" capture-pane -p -e -J -t 0 | sed -e "s|$SD|/home/u/long|g" > "$S/$out.ansi"
env -u TMUX tmux -S "$sock" display -p 'pid=#{pid} socket=#{socket_path}'
env -u TMUX tmux -S "$sock" kill-server
rm -rf "$H_DIR" "$SD/work-repositories"

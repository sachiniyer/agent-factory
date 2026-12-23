#!/bin/bash
# cap.sh <version> <label> <withkey 0|1> <onboarded 0|1> [W H]
set -u
S=$(dirname "$0"); v=$1; label=$2; key=$3; onb=$4; W=${5:-120}; H=${6:-40}
H_DIR=$(mktemp -d "$S/home.XXXX"); REPO=$(mktemp -d "$S/repo.XXXX")
git -C "$REPO" init -q && git -C "$REPO" -c user.email=a@b -c user.name=a commit -q --allow-empty -m init
[ "$onb" = 1 ] && echo '{"hasCompletedOnboarding":true,"theme":"dark"}' > "$H_DIR/.claude.json"
sock="/tmp/afcc.xHje/$label"
envs=(HOME="$H_DIR" XDG_CONFIG_HOME="$H_DIR/.config" CLAUDE_CONFIG_DIR= DISABLE_AUTOUPDATER=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 TERM=xterm-256color)
[ "$key" = 1 ] && envs+=(ANTHROPIC_API_KEY=sk-ant-dummy-0000000000000000)
env -u TMUX -u TMUX_PANE tmux -S "$sock" -f /dev/null new-session -d -x "$W" -y "$H" -c "$REPO" \
  "env -i PATH=/usr/bin:/bin ${envs[*]} $S/bin-$v/package/claude"
sleep 9
env -u TMUX tmux -S "$sock" capture-pane -p -e -J -t 0 > "$S/$label.ansi"
env -u TMUX tmux -S "$sock" capture-pane -p -J -t 0 > "$S/$label.txt"
env -u TMUX tmux -S "$sock" display -p 'pid=#{pid} socket=#{socket_path}'
env -u TMUX tmux -S "$sock" kill-server
echo "repo=$REPO home=$H_DIR"

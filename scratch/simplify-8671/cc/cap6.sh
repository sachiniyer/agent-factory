#!/bin/bash
# cap5.sh <version> <out> <W> <H> <mode: mcp1|mcp2|bypass|fresh> [keys...]
S=/tmp/claude-0/-root--af-sessions-simplify-8671-4G0Obl-workspace-simplify-8671/13320412-c526-4ef7-ac5a-7d1b7c5dc84e/scratchpad/cc; SD=/tmp/afcc.KD90
v=$1; out=$2; W=$3; H=$4; mode=$5; shift 5
H_DIR=$(mktemp -d "$S/home.XXXX"); REPO=$SD/proj; rm -rf "$REPO"; mkdir -p "$REPO"
git -C "$REPO" init -q && git -C "$REPO" -c user.email=a@b -c user.name=a commit -q --allow-empty -m init
trust="\"projects\":{\"$REPO\":{\"hasTrustDialogAccepted\":true,\"allowedTools\":[]}}"
args=""; envx=""
case $mode in
  mcp1) echo '{"mcpServers":{"probe":{"command":"true"}}}' > $REPO/.mcp.json
        echo "{\"hasCompletedOnboarding\":true,\"theme\":\"dark\",$trust}" > $H_DIR/.claude.json ;;
  mcp2) echo '{"mcpServers":{"probe":{"command":"true"},"probe-two":{"command":"true"}}}' > $REPO/.mcp.json
        echo "{\"hasCompletedOnboarding\":true,\"theme\":\"dark\",$trust}" > $H_DIR/.claude.json ;;
  bypass) echo "{\"hasCompletedOnboarding\":true,\"theme\":\"dark\",\"bypassPermissionsModeAccepted\":true,$trust}" > $H_DIR/.claude.json; [ -n "$MCP2" ] && echo '{"mcpServers":{"probe":{"command":"true"},"probe-two":{"command":"true"}}}' > $REPO/.mcp.json
        args="--dangerously-skip-permissions"; envx="IS_SANDBOX=1" ;;
  fresh) : ;;
esac
sock="$SD/s-$out"
env -u TMUX -u TMUX_PANE tmux -S "$sock" -f /dev/null new-session -d -x "$W" -y "$H" -c "$REPO" \
  "env -i PATH=/usr/bin:/bin HOME=$H_DIR XDG_CONFIG_HOME=$H_DIR/.config DISABLE_AUTOUPDATER=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 TERM=xterm-256color $envx $S/bin-$v/package/claude $args"
sleep 9
for k in "$@"; do env -u TMUX tmux -S "$sock" send-keys -t 0 "$k"; sleep 2; done
env -u TMUX tmux -S "$sock" capture-pane -p -e -J -t 0 | sed "s|$REPO|/home/u/proj|g" > "$S/$out.ansi"
env -u TMUX tmux -S "$sock" display -p 'pid=#{pid} socket=#{socket_path}' >/dev/null
env -u TMUX tmux -S "$sock" kill-server
rm -rf "$H_DIR" "$REPO"

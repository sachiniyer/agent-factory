#!/bin/bash
# e2e.sh <af-binary> <claude-version> <label> [pre-trust-repo 0|1]
S=/tmp/claude-0/-root--af-sessions-simplify-8671-4G0Obl-workspace-simplify-8671/13320412-c526-4ef7-ac5a-7d1b7c5dc84e/scratchpad
AF=$1; V=$2; L=$3; PRETRUST=${4:-0}; EXTRA=${5:-}
R=$(mktemp -d /tmp/afe.XXXX); OUT=$S/e2e/$L; rm -rf $OUT; mkdir -p $OUT
mkdir -p $R/home $R/af $R/t $R/run $R/shim $R/bin $R/repo
chmod 700 $R/run $R/t
for s in systemctl systemd-run launchctl loginctl; do printf '#!/bin/sh\necho "%s $*" >> %s/shim.log\nexit 1\n' $s $R > $R/shim/$s; chmod +x $R/shim/$s; done
if [ "${V#/}" != "$V" ]; then printf '#!/bin/sh\nexec %s\n' "$V" > $R/bin/claude; else printf '#!/bin/sh\nIS_SANDBOX=1 exec %s/cc/bin-%s/package/claude "$@"\n' $S $V > $R/bin/claude; fi; chmod +x $R/bin/claude
printf '[user]\n\temail = e2e@example.invalid\n\tname = e2e\n' > $R/home/.gitconfig
echo '{"hasCompletedOnboarding":true,"theme":"dark","bypassPermissionsModeAccepted":true}' > $R/home/.claude.json
ENV=(HOME=$R/home AF_HOME=$R/af TMUX_TMPDIR=$R/t XDG_RUNTIME_DIR=$R/run XDG_CONFIG_HOME=$R/home/.config
     PATH=$R/shim:$R/bin:/usr/bin:/bin TERM=xterm-256color DISABLE_AUTOUPDATER=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1)
E() { env -i "${ENV[@]}" "$@"; }
T() { E tmux -L default "$@"; }
E git -C $R/repo init -q -b main && echo hi > $R/repo/README
[ -n "$MCP2" ] && echo '{"mcpServers":{"probe":{"command":"true"},"probe-two":{"command":"true"}}}' > $R/repo/.mcp.json
E git -C $R/repo add . && E git -C $R/repo commit -q -m init
if [ "$PRETRUST" = 1 ]; then
  printf '{"hasCompletedOnboarding":true,"theme":"dark","bypassPermissionsModeAccepted":true,"projects":{"%s":{"hasTrustDialogAccepted":true,"allowedTools":[]}}}\n' $R/repo > $R/home/.claude.json
fi
E $AF config set network.listen_addr "" >$OUT/config.out 2>&1
T new-session -d -s driver -x 200 -y 50 "cd $R/repo && timeout -s TERM 300 $AF --daemon > $R/daemon.out 2>&1"
sleep 4
[ -n "$KEEP_DEAD" ] && T set -g remain-on-exit on
(cd $R/repo && E timeout 240 $AF sessions create e2e $EXTRA --program claude --prompt "Reply with just the word PINEAPPLE" > $OUT/create.out 2>&1; echo "rc=$?" >> $OUT/create.out) &
CP=$!
n=0; last=""
while kill -0 $CP 2>/dev/null && [ $n -lt 2400 ]; do
  for s in $(T list-sessions -F '#{session_name}' 2>/dev/null | grep -v '^driver$'); do
    f=$(T capture-pane -p -J -t "$s" 2>/dev/null; T display -p -t "$s" 'dead=#{pane_dead} status=#{pane_dead_status} cmd=#{pane_current_command}' 2>/dev/null)
    if [ "$f" != "$last" ]; then printf '=== frame %s %s
%s
' "$n" "$(date +%T.%N | cut -c1-12)" "$f" >> $OUT/frames.txt; last="$f"; fi
  done
  n=$((n+1)); sleep 0.1
done
wait $CP
sleep 6
T list-sessions -F '#{session_name}' > $OUT/sessions.txt 2>&1
for s in $(grep -v '^driver$' $OUT/sessions.txt); do
  T list-panes -t "$s" -F '#{pane_dead} #{pane_current_command} #{pane_current_path}' >> $OUT/panes.txt 2>&1
  T capture-pane -p -J -t "$s" > $OUT/pane-$s.txt 2>&1
done
python3 -I -c "import json,sys; d=json.load(open(sys.argv[1])); [print(k, v.get('hasTrustDialogAccepted')) for k,v in d.get('projects',{}).items()]" $R/home/.claude.json > $OUT/trust.txt 2>&1
E $AF sessions list > $OUT/list.txt 2>&1
cp $R/shim.log $OUT/ 2>/dev/null
(cd $R/repo && E timeout 60 $AF sessions kill e2e > $OUT/kill.out 2>&1)
T display -p 'pid=#{pid} socket=#{socket_path}' > $OUT/teardown.txt
T kill-server >> $OUT/teardown.txt 2>&1
sleep 2
ps -eo pid,args | grep -F "$R" | grep -v grep > $OUT/leftover.txt
echo "R=$R"; cat $OUT/create.out; echo "--- panes"; cat $OUT/panes.txt; echo "--- trust"; cat $OUT/trust.txt; echo "--- leftover"; cat $OUT/leftover.txt; echo "--- shim"; cat $OUT/shim.log 2>/dev/null

#!/bin/bash
S=$(dirname "$0"); v=$1
[ -x $S/bin-$v/package/claude ] || { mkdir -p $S/bin-$v && (cd $S/bin-$v && timeout 300 npm pack @anthropic-ai/claude-code-linux-x64@$v --silent >/dev/null 2>&1 && tar xzf *.tgz && rm -f *.tgz); }
$S/cap.sh $v v$v 1 1 >/dev/null 2>&1
t=$(grep -c 'Trust this folder?' $S/v$v.txt); q=$(grep -c 'Is this a project you created' $S/v$v.txt); f=$(grep -o '[Ee]nter to confirm.*' $S/v$v.txt)
echo "$v title=$t question=$q footer=[$f]"

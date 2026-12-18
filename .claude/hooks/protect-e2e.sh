#!/bin/sh
# PreToolUse hook for Edit, Write, MultiEdit and NotebookEdit: asks the user
# before an agent changes the end-to-end tests or the package boundary test,
# the tests that say what Herdrex must do (AGENTS.md, Testing). It only sees
# the editing tools: a shell command can still change these files, so CI and
# review are the backstop.
command -v jq >/dev/null 2>&1 || exit 0
path=$(jq -r '.tool_input.file_path // .tool_input.notebook_path // empty')
root=${CLAUDE_PROJECT_DIR:-$(pwd)}
case $path in
"$root"/*) rel=${path#"$root"/} ;;
*) rel=$path ;;
esac
case $rel in
internal/e2e/* | scripts/livetest/* | internal/architecture_test.go)
	reason="$rel is a protected test. Changing it changes what Herdrex is checked against: confirm the test, not the code, is wrong."
	jq -n --arg r "$reason" '{hookSpecificOutput: {hookEventName: "PreToolUse", permissionDecision: "ask", permissionDecisionReason: $r}}'
	;;
esac
exit 0

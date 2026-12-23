#!/bin/sh
# A deterministic local CLI for each wire format. No model or GitHub calls.
set -eu
prompt=$(cat)
case "$*" in
 *explain.schema.json*) echo '{"summary":"check backup","changes":[]}' ; exit 0 ;;
esac
stage=$(printf '%s\n' "$prompt" | head -1 | cut -d' ' -f2)
echo "$stage" >> "$HOME/stages"
# Check that the host actually handed off the previous reports.
case "$stage" in
 orchestrator) printf '%s' "$prompt" | grep -q 'checked scout' ;;
 builder) printf '%s' "$prompt" | grep -q 'checked orchestrator' ;;
 tester) printf '%s' "$prompt" | grep -q 'checked builder' ;;
 reviewer) printf '%s' "$prompt" | grep -q 'checked tester' ;;
esac
case "$stage" in
 scout) status=scouted ;;
 orchestrator)
  status=planned
  case "$prompt" in *"question please"*) status=needs_info ;; esac ;;
 builder)
  status=built
  case "$prompt" in
   *"include key"*) echo unsafe > .env ;;
   *"revise backup"*) echo revision > backup ;;
   *"Add backup"*) echo initial > backup ;;
   *) exit 9 ;;
  esac ;;
 tester)
  status=pass
  case "$prompt" in
   *"cannot test"*) status=blocked ;;
   *"always fail"*) status=fail ;;
   *"retry test"*) if [ ! -f "$HOME/retried" ]; then touch "$HOME/retried"; status=fail; fi ;;
  esac ;;
 reviewer)
  status=approved
  case "$prompt" in
   *"tamper"*) echo unreviewed > backup ;;
   *"retry review"*) if [ ! -f "$HOME/reviewed" ]; then touch "$HOME/reviewed"; status=changes_required; fi ;;
  esac ;;
 *) exit 10 ;;
esac
case "$prompt" in *"skip workflow"*) status=ready ;; esac
result='{"status":"'$status'","summary":"checked '$stage'","lessons":"","dependencies":[]}'
case "$stage:$prompt" in
 scout:*"inspect cluster"*)
  case "$prompt" in
    *"observed-pod"*) ;;
    *) result='{"status":"kubectl","summary":"get media pods","lessons":"","dependencies":[]}' ;;
  esac ;;
esac
escaped=$(printf '%s' "$result" | sed 's/"/\\"/g')
case "${0##*/}" in
 codex)
  test -z "${GH_TOKEN:-}"
  echo '{"type":"turn.started"}'
  echo '{"type":"item.started","item":{"type":"command_execution","command":"go test ./..."}}'
  printf '{"type":"item.completed","item":{"type":"agent_message","text":"%s"}}\n' "$escaped"
  echo '{"type":"turn.completed","usage":{"input_tokens":11,"cached_input_tokens":4,"output_tokens":5}}' ;;
 claude)
  echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}'
  printf '{"type":"result","structured_output":%s,"total_cost_usd":0.25}\n' "$result" ;;
 copilot)
  echo '{"type":"tool.execution_start","data":{"toolName":"bash","arguments":{"command":"go test ./..."}}}'
  printf '{"type":"assistant.message","data":{"content":"%s"}}\n' "$escaped"
  echo '{"type":"session.usage_checkpoint","data":{"totalNanoAiu":2000000000}}' ;;
esac

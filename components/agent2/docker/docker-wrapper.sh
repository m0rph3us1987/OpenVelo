#!/bin/bash
# OpenVelo docker wrapper (installed as /usr/local/bin/docker, ahead of the
# real CLI in /usr/bin). When the orchestrator gave this agent access to the
# host Docker daemon it sets OPENVELO_AGENT_NAME; every container and image
# the agent creates is then labelled openvelo.agent=<name> so the
# orchestrator can remove them when the job ends. Compose resources are
# tracked through COMPOSE_PROJECT_NAME instead.
REAL=/usr/bin/docker

if [ -z "$OPENVELO_AGENT_NAME" ]; then
  exec "$REAL" "$@"
fi

args=("$@")
n=${#args[@]}
i=0
# Skip global options (and their values) in front of the subcommand.
while [ "$i" -lt "$n" ]; do
  case "${args[$i]}" in
    --config|-c|--context|-H|--host|-l|--log-level|--tlscacert|--tlscert|--tlskey)
      i=$((i + 2)) ;;
    -*)
      i=$((i + 1)) ;;
    *)
      break ;;
  esac
done

insert=-1
cmd="${args[$i]}"
sub="${args[$((i + 1))]}"
case "$cmd" in
  run|create|build)
    insert=$((i + 1)) ;;
  container)
    case "$sub" in run|create) insert=$((i + 2)) ;; esac ;;
  image|builder)
    [ "$sub" = "build" ] && insert=$((i + 2)) ;;
  buildx)
    case "$sub" in build|b) insert=$((i + 2)) ;; esac ;;
esac

if [ "$insert" -lt 0 ]; then
  exec "$REAL" "$@"
fi

exec "$REAL" "${args[@]:0:$insert}" --label "openvelo.agent=$OPENVELO_AGENT_NAME" "${args[@]:$insert}"

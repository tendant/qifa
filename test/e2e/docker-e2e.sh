#!/usr/bin/env bash
# End-to-end test for Docker deploys: build, push to a local zot registry,
# pull and run on a throwaway SSH+Docker host behind kamal-proxy, including
# zero downtime under load. See CONTRIBUTING.md.
#
#   test/e2e/docker-e2e.sh        (make test-e2e)
set -euo pipefail

ROOT_DIR=$(CDPATH= cd -- "$(dirname "$0")/../.." && pwd)
E2E_DIR="$ROOT_DIR/test/e2e"
TMP_DIR="$E2E_DIR/.tmp"
SSH_DIR="$TMP_DIR/ssh"
BIN_DIR="$TMP_DIR/bin"
RUN_ROOT=${RUN_ROOT:-$(mktemp -d /tmp/qifa-docker-e2e-XXXXXX)}
WEB_DIR="$RUN_ROOT/web-run"
WORKER_DIR="$RUN_ROOT/worker-run"
COMPOSE_FILE="$E2E_DIR/docker-compose.yml"
REGISTRY_HOST="zottest:5001"
REGISTRY_USER="testuser"
REGISTRY_PASSWORD_VALUE="testpass"
# Host ports. A port set in the environment is used as given; otherwise the
# default, or the next free port after it when something on this machine
# already listens there (a local registry on 5001, an app on 8080). Inside
# the compose network the registry is always zottest:5001.
taken_ports=" "
# Ports Docker has published for other containers count as taken even when
# nothing answers on them (Docker Desktop reserves them in its VM). Our own
# compose project's are not: it is torn down before starting.
docker_ports=" $(docker ps --format '{{.Label "com.docker.compose.project"}} {{.Ports}}' 2>/dev/null \
  | awk '$1 != "e2e"' | grep -oE ':[0-9]+->' | sed 's/[^0-9]//g' | sort -u | tr '\n' ' ' || true)"
port_in_use() { [[ "$docker_ports" == *" $1 "* ]] || (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
pick_port() {
  local var=$1 port=$2 given=${!1:-}
  if [[ -n "$given" ]]; then
    port=$given
  else
    local tries=0
    while port_in_use "$port" || [[ "$taken_ports" == *" $port "* ]]; do
      port=$((port + 1)); tries=$((tries + 1))
      if (( tries > 200 )); then echo "no free port near $2 for $var; set $var" >&2; exit 1; fi
    done
    [[ "$port" != "$2" ]] && echo "e2e: port $2 is in use; $var=$port" >&2
  fi
  taken_ports+="$port "
  printf -v "$var" '%s' "$port"
}
pick_port QIFA_E2E_ZOT_PORT 5001
pick_port QIFA_E2E_SSH_PORT 2222
pick_port QIFA_E2E_DOCKER_PORT 23750
pick_port QIFA_E2E_HTTP_PORT 8080
ZOT_PORT=$QIFA_E2E_ZOT_PORT
SSH_PORT=$QIFA_E2E_SSH_PORT
DOCKER_PORT=$QIFA_E2E_DOCKER_PORT
HTTP_PORT=$QIFA_E2E_HTTP_PORT
export QIFA_E2E_ZOT_PORT=$ZOT_PORT QIFA_E2E_SSH_PORT=$SSH_PORT QIFA_E2E_DOCKER_PORT=$DOCKER_PORT QIFA_E2E_HTTP_PORT=$HTTP_PORT

# The script later points DOCKER_HOST at the deploy host's inner daemon and
# moves HOME; teardown must talk to the outer daemon that runs the compose
# project, with the original HOME (Docker Desktop's context lives there).
ORIG_HOME=$HOME
ORIG_DOCKER_HOST=${DOCKER_HOST:-}

cleanup() {
  if [[ "${KEEP_E2E_ENV:-0}" != "1" ]]; then
    (
      export HOME="$ORIG_HOME"
      if [[ -n "$ORIG_DOCKER_HOST" ]]; then export DOCKER_HOST="$ORIG_DOCKER_HOST"; else unset DOCKER_HOST; fi
      docker compose -f "$COMPOSE_FILE" down -v >/dev/null 2>&1 || true
    )
  fi
  if [[ "${KEEP_E2E_ENV:-0}" != "1" ]]; then
    rm -rf "$RUN_ROOT"
  fi
}

trap cleanup EXIT

mkdir -p "$SSH_DIR" "$BIN_DIR" "$WEB_DIR" "$WORKER_DIR"

if [[ ! -f "$SSH_DIR/id_ed25519" ]]; then
  ssh-keygen -q -t ed25519 -N "" -f "$SSH_DIR/id_ed25519"
fi
cp "$SSH_DIR/id_ed25519.pub" "$SSH_DIR/authorized_keys"

docker compose -f "$COMPOSE_FILE" down -v >/dev/null 2>&1 || true
docker compose -f "$COMPOSE_FILE" up -d --build zot deploy-host

wait_for() {
  local label=$1
  local command=$2
  local attempts=${3:-60}
  local delay=${4:-1}

  for _ in $(seq 1 "$attempts"); do
    if bash -lc "$command" >/dev/null 2>&1; then
      return 0
    fi
    sleep "$delay"
  done

  echo "timed out waiting for $label" >&2
  return 1
}

wait_for "zot registry" "curl -fsS -u $REGISTRY_USER:$REGISTRY_PASSWORD_VALUE http://127.0.0.1:$ZOT_PORT/v2/"
wait_for "deploy host ssh" "ssh-keyscan -p $SSH_PORT 127.0.0.1 >/dev/null 2>&1"
wait_for "deploy host docker daemon" "unset DOCKER_TLS_VERIFY DOCKER_CERT_PATH DOCKER_TLS_CERTDIR; DOCKER_HOST=tcp://127.0.0.1:$DOCKER_PORT docker info"

HOME_DIR="$TMP_DIR/home"
mkdir -p "$HOME_DIR/.ssh"
cp "$SSH_DIR/id_ed25519" "$HOME_DIR/.ssh/id_ed25519"
chmod 600 "$HOME_DIR/.ssh/id_ed25519"
ssh-keyscan -p $SSH_PORT 127.0.0.1 > "$HOME_DIR/.ssh/known_hosts"
printf 'zottest 127.0.0.1\n' > "$TMP_DIR/hosts.aliases"

export HOME="$HOME_DIR"
# ssh finds ~/.ssh from the account, not $HOME: name the test's key and
# known_hosts explicitly.
host_ssh() {
  ssh -p "$SSH_PORT" -o BatchMode=yes -o UserKnownHostsFile="$HOME_DIR/.ssh/known_hosts" \
    -i "$HOME_DIR/.ssh/id_ed25519" root@127.0.0.1 "$@"
}
export DOCKER_HOST="tcp://127.0.0.1:$DOCKER_PORT"
export HOSTALIASES="$TMP_DIR/hosts.aliases"
export REGISTRY_PASSWORD="$REGISTRY_PASSWORD_VALUE"
unset DOCKER_TLS_CERTDIR
unset DOCKER_TLS_VERIFY
unset DOCKER_CERT_PATH

go build -o "$BIN_DIR/qifa" "$ROOT_DIR/cmd/qifa"

cat > "$WEB_DIR/qifa.yaml" <<EOF
service: demo-web
image: $REGISTRY_HOST/demo-web

servers:
  web:
    hosts:
      - 127.0.0.1:$SSH_PORT
    port: 3000

# No proxy_boot block and no `qifa proxy boot`: the first deploy boots
# kamal-proxy on the host itself, because proxy: names a host.
proxy:
  host: localhost
  app_port: 3000

healthcheck:
  path: /up
  interval: 2s
  timeout: 5s

registry:
  server: $REGISTRY_HOST
  username: $REGISTRY_USER
  password_env: REGISTRY_PASSWORD

env:
  clear:
    APP_ENV: test
    APP_VERSION: dev
  secret: []

builder:
  context: $E2E_DIR/demo-app
  dockerfile: $E2E_DIR/demo-app/Dockerfile

ssh:
  user: root
  key: ~/.ssh/id_ed25519
EOF

cat > "$WORKER_DIR/qifa.yaml" <<EOF
service: demo-worker
image: $REGISTRY_HOST/demo-worker

servers:
  worker:
    hosts:
      - 127.0.0.1:$SSH_PORT
    # A network another tool owns, as a Compose project's default network
    # would be; qifa joins it but never creates it.
    networks:
      - shop_default

proxy:
  host: localhost
  app_port: 3000

healthcheck:
  path: /up
  interval: 2s
  timeout: 5s

registry:
  server: $REGISTRY_HOST
  username: $REGISTRY_USER
  password_env: REGISTRY_PASSWORD

env:
  clear:
    APP_ENV: test
  secret: []

builder:
  context: $E2E_DIR/demo-app
  dockerfile: $E2E_DIR/demo-app/Dockerfile

ssh:
  user: root
  key: ~/.ssh/id_ed25519
EOF

(
  cd "$WEB_DIR"
  # setup: Docker present, the deploy user in the docker group; idempotent.
  host_ssh 'id deploy >/dev/null 2>&1 || adduser -D deploy'
  "$BIN_DIR/qifa" setup --deploy-user deploy
  host_ssh 'id -nG deploy' | tr ' ' '\n' | grep -qx docker \
    || { echo "FAIL: setup did not put deploy in the docker group" >&2; exit 1; }
  "$BIN_DIR/qifa" setup --deploy-user deploy | grep -q "added" && { echo "FAIL: second setup changed something" >&2; exit 1; }
  # The deploy boots the proxy where it is missing, with no separate step.
  host_ssh "docker ps -q --filter name=^kamal-proxy\$" | grep -q . \
    && { echo "FAIL: kamal-proxy already runs before the first deploy" >&2; exit 1; }
  "$BIN_DIR/qifa" deploy 2>&1 | tee "$RUN_ROOT/first-deploy.log"
  grep -q "kamal-proxy is not running on .*; booting it" "$RUN_ROOT/first-deploy.log" \
    || { echo "FAIL: the first deploy did not boot kamal-proxy" >&2; exit 1; }
  proxy_id="$(host_ssh "docker ps -q --filter name=^kamal-proxy\$")"
  [ -n "$proxy_id" ] || { echo "FAIL: kamal-proxy is not running after the deploy" >&2; exit 1; }
  # qifa proxy boot, with proxy_boot.hosts defaulted to the web role's host,
  # finds that proxy and leaves it alone.
  "$BIN_DIR/qifa" proxy boot
  [ "$(host_ssh "docker ps -q --filter name=^kamal-proxy\$")" = "$proxy_id" ] \
    || { echo "FAIL: qifa proxy boot replaced the running proxy" >&2; exit 1; }
  curl -fsS -H 'Host: localhost' http://127.0.0.1:$HTTP_PORT/up
  curl -fsS -H 'Host: localhost' http://127.0.0.1:$HTTP_PORT/version
  "$BIN_DIR/qifa" deploy
  curl -fsS -H 'Host: localhost' http://127.0.0.1:$HTTP_PORT/up
  "$BIN_DIR/qifa" status
  "$BIN_DIR/qifa" logs
  "$BIN_DIR/qifa" app exec "echo web-ok"
)

# Zero downtime: requests through kamal-proxy must not fail while the web
# role moves between versions, on deploy and on rollback. One client sends
# requests back to back for the whole operation; each response records the
# version that answered, so the check also proves the switch happened under
# load rather than before or after it. A redeploy of the live version is
# covered too: its replacement runs beside it under an alternate name.
LOAD_LOG="$RUN_ROOT/load.log"
LOAD_STOP="$RUN_ROOT/load.stop"

set_app_version() {
  sed -i.bak "s/^    APP_VERSION: .*/    APP_VERSION: $1/" "$WEB_DIR/qifa.yaml"
}

load_start() {
  : > "$LOAD_LOG"
  rm -f "$LOAD_STOP"
  (
    while [[ ! -f "$LOAD_STOP" ]]; do
      r=$(curl -s --max-time 3 -H 'Host: localhost' -w ' %{http_code}' "http://127.0.0.1:$HTTP_PORT/version" 2>/dev/null || true)
      printf '%s\n' "$(printf '%s' "$r" | tr -d '\n')" >> "$LOAD_LOG"
    done
  ) &
  LOAD_PID=$!
}

# load_check <from> <to> <what>
load_check() {
  local from=$1 to=$2 what=$3
  sleep 2 # keep requesting past the switch
  touch "$LOAD_STOP"
  wait "$LOAD_PID"
  local total failed seen
  total=$(wc -l < "$LOAD_LOG" | tr -d ' ')
  failed=$(grep -vc ' 200$' "$LOAD_LOG" || true)
  seen=$(grep -o '"version":"[^"]*"' "$LOAD_LOG" | cut -d'"' -f4 | uniq | paste -sd' ' -)
  echo "zero downtime ($what): $total requests, $failed failed, versions: $seen"
  if [[ "$failed" != 0 ]]; then
    echo "FAIL: $failed request(s) failed during $what (count, status; 000 = no response):" >&2
    grep -v ' 200$' "$LOAD_LOG" | awk '{print $NF}' | sort | uniq -c >&2
    exit 1
  fi
  if [[ "$total" -lt 20 ]]; then
    echo "FAIL: only $total requests during $what; the check proves nothing" >&2
    exit 1
  fi
  local want="$from $to"
  [[ "$from" == "$to" ]] && want="$from"
  if [[ "$seen" != "$want" ]]; then
    echo "FAIL: during $what expected versions \"$want\", saw \"$seen\"" >&2
    exit 1
  fi
}

(
  cd "$WEB_DIR"
  set_app_version zd1
  "$BIN_DIR/qifa" deploy --version zd1
  curl -fsS -H 'Host: localhost' "http://127.0.0.1:$HTTP_PORT/version" | grep -q '"zd1"'

  load_start
  set_app_version zd2
  "$BIN_DIR/qifa" deploy --version zd2
  load_check zd1 zd2 "deploy"

  # A rollback renders today's env, so put the old value back first.
  load_start
  set_app_version zd1
  # --json, so the zero-downtime rollback also checks the event stream.
  "$BIN_DIR/qifa" rollback zd1 --json > "$RUN_ROOT/rollback.jsonl"
  load_check zd2 zd1 "rollback"
  head -n1 "$RUN_ROOT/rollback.jsonl" | grep -q '"type":"start".*"command":"rollback"' \
    || { echo "FAIL: rollback --json does not start with a start event" >&2; cat "$RUN_ROOT/rollback.jsonl" >&2; exit 1; }
  grep -q '"type":"event".*"event_type":"deployed"' "$RUN_ROOT/rollback.jsonl" \
    || { echo "FAIL: rollback --json has no deployed event" >&2; cat "$RUN_ROOT/rollback.jsonl" >&2; exit 1; }
  tail -n1 "$RUN_ROOT/rollback.jsonl" | grep -q '"type":"result".*"ok":true' \
    || { echo "FAIL: rollback --json does not end with an ok result" >&2; cat "$RUN_ROOT/rollback.jsonl" >&2; exit 1; }

  # The live version again: replaced beside itself, not in place.
  load_start
  "$BIN_DIR/qifa" deploy --version zd1
  load_check zd1 zd1 "same-version redeploy"
  docker --host "$DOCKER_HOST" ps --format '{{.Names}}' | grep -qx 'demo-web-web-zd1-r' \
    || { echo "FAIL: same-version redeploy did not run as demo-web-web-zd1-r" >&2; exit 1; }

  # status: the same per-host layout as native mode.
  "$BIN_DIR/qifa" status > "$RUN_ROOT/status.out"
  for want in "^  web      zd1  running  demo-web-web-zd1-r\$" "^  versions zd1 zd2" "^  rollback zd2\$" "^  route    localhost -> demo-web-web-zd1-r:3000 (running)\$"; do
    grep -q "$want" "$RUN_ROOT/status.out" || { echo "FAIL: status lacks /$want/:" >&2; cat "$RUN_ROOT/status.out" >&2; exit 1; }
  done
  # status --json: the same facts, and stdout holds the JSON alone.
  "$BIN_DIR/qifa" status --json > "$RUN_ROOT/status.json"
  for want in '^{$' '"mode": "docker"' '"version": "zd1"' '"rollback": "zd2"' '"route": "localhost -> demo-web-web-zd1-r:3000 (running)"'; do
    grep -q "$want" "$RUN_ROOT/status.json" || { echo "FAIL: status --json lacks /$want/:" >&2; cat "$RUN_ROOT/status.json" >&2; exit 1; }
  done
  [ "$(tail -n1 "$RUN_ROOT/status.json")" = "}" ] || { echo "FAIL: status --json has trailing output" >&2; cat "$RUN_ROOT/status.json" >&2; exit 1; }

  # remove --purge: containers, route and the env files holding secrets go.
  "$BIN_DIR/qifa" remove --purge
  [ -z "$(docker --host "$DOCKER_HOST" ps -aq --filter label=qifa.service=demo-web)" ] \
    || { echo "FAIL: containers left after remove" >&2; exit 1; }
  host_ssh 'ls /tmp/demo-web-web-*.env 2>/dev/null' \
    && { echo "FAIL: env files left after remove --purge" >&2; exit 1; }
  echo "remove --purge: containers and env files gone"
)

(
  cd "$WORKER_DIR"
  # Beside Docker Compose: with shop_default missing, the deploy refuses
  # before it starts anything.
  if "$BIN_DIR/qifa" deploy > "$RUN_ROOT/worker-missing-net.log" 2>&1; then
    echo "FAIL: the worker deployed without its shop_default network" >&2; exit 1
  fi
  grep -q "shop_default not found" "$RUN_ROOT/worker-missing-net.log" \
    || { echo "FAIL: the deploy did not name the missing network:" >&2; cat "$RUN_ROOT/worker-missing-net.log" >&2; exit 1; }
  [ -z "$(docker --host "$DOCKER_HOST" ps -aq --filter label=qifa.service=demo-worker)" ] \
    || { echo "FAIL: containers created before the network check" >&2; exit 1; }
  # Stand in for the Compose project: its network and one service on it,
  # run from the demo image already on the host.
  shop_image="$(docker --host "$DOCKER_HOST" images --format '{{.Repository}}:{{.Tag}}' | grep "^$REGISTRY_HOST/demo-web:" | head -1)"
  docker --host "$DOCKER_HOST" network create shop_default >/dev/null
  docker --host "$DOCKER_HOST" run -d --name shop-db --network shop_default "$shop_image" >/dev/null
  "$BIN_DIR/qifa" deploy
  # Both ways by name: the worker reaches shop-db, and shop-db reaches the
  # worker by its role alias.
  "$BIN_DIR/qifa" app exec "wget -qO- http://shop-db:3000/up" \
    || { echo "FAIL: the worker cannot reach shop-db over shop_default" >&2; exit 1; }
  docker --host "$DOCKER_HOST" exec shop-db wget -qO- http://demo-worker-worker:3000/up \
    || { echo "FAIL: shop-db cannot reach the worker as demo-worker-worker" >&2; exit 1; }
  echo "networks: the worker and shop-db reach each other over shop_default"
  sleep 1
  "$BIN_DIR/qifa" deploy
  "$BIN_DIR/qifa" rollback
  "$BIN_DIR/qifa" status
  "$BIN_DIR/qifa" logs
  "$BIN_DIR/qifa" app exec "echo worker-ok"
)

docker --host "$DOCKER_HOST" ps
docker --host "$DOCKER_HOST" images | grep "$REGISTRY_HOST/demo"

printf "\nPASS: docker e2e\n"
if [[ "${KEEP_E2E_ENV:-0}" == "1" ]]; then
  echo "environment kept running"
fi

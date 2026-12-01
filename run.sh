#!/usr/bin/env bash
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
api_port=${MINIDOCK_API_PORT:-8080}
socket_path=${MINIDOCK_SOCKET:-/tmp/minidock-runtime.sock}
data_root=${MINIDOCK_DATA_DIR:-$HOME/.local/share/minidock}
images_dir=${MINIDOCK_IMAGES_DIR:-$data_root/images}
containers_dir=${MINIDOCK_CONTAINERS_DIR:-$data_root/containers}
state_file=${MINIDOCK_STATE_FILE:-$data_root/state.json}
maven_cache=${MINIDOCK_MAVEN_CACHE:-/tmp/minidock-maven-cache}
api_url="http://127.0.0.1:$api_port"
go_log=$(mktemp /tmp/minidock-go.XXXXXX.log)
java_log=$(mktemp /tmp/minidock-java.XXXXXX.log)
go_sudo_pid=
java_pid=
build_pid=
build_log=$(mktemp /tmp/minidock-build.XXXXXX.log)
services_started=false

if [[ -t 1 && -z ${NO_COLOR:-} && ${TERM:-dumb} != dumb ]]; then
  purple=$'\033[1;35m'
  cyan=$'\033[1;36m'
  green=$'\033[1;32m'
  if [[ ${TERM:-} == linux ]]; then
    orange=$'\033[0;33m'
  else
    orange=$'\033[1;38;5;208m'
  fi
  yellow=$'\033[1;33m'
  red=$'\033[1;31m'
  muted=$'\033[0;90m'
  reset=$'\033[0m'
else
  purple= cyan= green= orange= yellow= red= muted= reset=
fi

render_status_dot() {
  local phase=$1 label=$2
  if [[ $phase == on ]]; then
    printf '\r%s  ●%s  %s\033[K' "$orange" "$reset" "$label"
  else
    printf '\r     %s\033[K' "$label"
  fi
}

finish_status_dot() {
  local color=$1 text=$2
  if [[ -t 1 ]]; then
    printf '\r%s  ●%s  %s\033[K\n' "$color" "$reset" "$text"
  else
    printf '%s  ●%s  %s\n' "$color" "$reset" "$text"
  fi
}

show_banner() {
  printf '\n%s╭──────────────────────────────────────────────╮%s\n' "$purple" "$reset"
  printf '%s│%s  %s◆ MINIDOCK%s  %sLightweight Linux containers%s       %s│%s\n' "$purple" "$reset" "$purple" "$reset" "$muted" "$reset" "$purple" "$reset"
  printf '%s╰──────────────────────────────────────────────╯%s\n\n' "$purple" "$reset"
}

show_failure_log() {
  if [[ -s $build_log ]]; then
    printf '\n%sBuild output:%s\n' "$muted" "$reset" >&2
    cat "$build_log" >&2
  fi
}

cleanup() {
  rc=$?
  trap - EXIT INT TERM
  [[ -z $java_pid ]] || { kill "$java_pid" 2>/dev/null || true; wait "$java_pid" 2>/dev/null || true; }
  if [[ -n $go_sudo_pid ]]; then
    sudo -n pkill -TERM -P "$go_sudo_pid" 2>/dev/null || true
    kill "$go_sudo_pid" 2>/dev/null || true
    wait "$go_sudo_pid" 2>/dev/null || true
  fi
  if ((rc != 0 && rc != 130 && rc != 143)) && [[ $services_started == true ]]; then
    echo "MiniDock stopped unexpectedly. Recent service output:" >&2
    tail -n 30 "$go_log" "$java_log" >&2 2>/dev/null || true
  fi
  if [[ -n $build_pid ]]; then
    kill "$build_pid" 2>/dev/null || true
    wait "$build_pid" 2>/dev/null || true
  fi
  rm -f "$go_log" "$java_log" "$build_log"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ $(uname -s) != Linux ]]; then
  echo "MiniDock requires Linux." >&2
  exit 1
fi
for tool in go java curl make sudo; do
  command -v "$tool" >/dev/null || { echo "Required command '$tool' was not found on PATH." >&2; exit 1; }
done
if [[ -S $socket_path ]]; then
  socket_state=$(python3 - "$socket_path" <<'PY'
import errno
import socket
import sys

connection = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
try:
    connection.connect(sys.argv[1])
except OSError as error:
    if error.errno in (errno.ECONNREFUSED, errno.ENOENT):
        print("stale")
    else:
        print("unknown")
else:
    print("active")
finally:
    connection.close()
PY
)
  case $socket_state in
    active)
      echo "MiniDock runtime is already listening on $socket_path; stop that instance or choose another MINIDOCK_SOCKET." >&2
      exit 1
      ;;
    stale)
      echo "Removing stale MiniDock runtime socket at $socket_path."
      sudo rm -f -- "$socket_path"
      ;;
    *)
      echo "Could not safely determine whether $socket_path is active; leaving it untouched." >&2
      exit 1
      ;;
  esac
fi
if curl --noproxy '*' --max-time 1 -fsS "$api_url/api/v1/images" >/dev/null 2>&1; then
  echo "A service is already responding at $api_url; choose another MINIDOCK_API_PORT." >&2
  exit 1
fi
sudo -v

export MINIDOCK_SOCKET=$socket_path
export MINIDOCK_API_URL=$api_url
export MINIDOCK_IMAGES_DIR=$images_dir
export MINIDOCK_CONTAINERS_DIR=$containers_dir
export MINIDOCK_STATE_FILE=$state_file
mkdir -p "$images_dir" "$containers_dir" "$(dirname "$state_file")"

show_banner
printf '%s  1/2%s  Building MiniDock\n' "$cyan" "$reset"
if [[ -t 1 ]]; then
  make -s -C "$repo" build MAVEN_ARGS="-Dmaven.repo.local=$maven_cache" >"$build_log" 2>&1 &
  build_pid=$!
  blink=0
  while kill -0 "$build_pid" 2>/dev/null; do
    if ((blink % 2 == 0)); then
      render_status_dot on "Compiling Go runtime and Java control plane…"
    else
      render_status_dot off "Compiling Go runtime and Java control plane…"
    fi
    blink=$((blink + 1))
    sleep 0.3
  done
  if wait "$build_pid"; then
    build_pid=
    finish_status_dot "$green" "Build complete."
  else
    build_status=$?
    build_pid=
    finish_status_dot "$red" "Build failed." >&2
    show_failure_log
    exit "$build_status"
  fi
else
  if make -s -C "$repo" build MAVEN_ARGS="-Dmaven.repo.local=$maven_cache" >"$build_log" 2>&1; then
    finish_status_dot "$green" "Build complete."
  else
    build_status=$?
    finish_status_dot "$red" "Build failed." >&2
    show_failure_log
    exit "$build_status"
  fi
fi

printf '\n%s  2/2%s  Starting MiniDock services\n' "$cyan" "$reset"
sudo -E env MINIDOCK_SOCKET="$socket_path" MINIDOCK_SOCKET_GID="$(id -g)" \
  MINIDOCK_HOST_UID="$(id -u)" MINIDOCK_HOST_GID="$(id -g)" \
  MINIDOCK_CONTAINERS_DIR="$containers_dir" \
  MINIDOCK_CGROUP_ROOT="${MINIDOCK_CGROUP_ROOT:-}" \
  "$repo/bin/minidockd" >"$go_log" 2>&1 &
go_sudo_pid=$!
services_started=true
for i in $(seq 1 80); do
  [[ -S $socket_path ]] && break
  kill -0 "$go_sudo_pid" 2>/dev/null || break
  if [[ -t 1 ]]; then
    if ((i % 2 == 1)); then
      render_status_dot on "Go runtime"
    else
      render_status_dot off "Go runtime"
    fi
  fi
  sleep 0.25
done
if [[ ! -S $socket_path ]]; then
  finish_status_dot "$red" "Go runtime ${red}failed${reset}"
  echo "Go runtime did not create $socket_path" >&2
  exit 1
fi
finish_status_dot "$green" "Go runtime ${green}ready${reset}"

(cd "$repo/java-control-plane" && ./mvnw -Dmaven.repo.local="$maven_cache" \
  spring-boot:run "-Dspring-boot.run.arguments=--server.port=$api_port") >"$java_log" 2>&1 &
java_pid=$!
ready=false
for i in $(seq 1 120); do
  if curl --noproxy '*' -fsS "$api_url/api/v1/images" >/dev/null 2>&1; then ready=true; break; fi
  kill -0 "$java_pid" 2>/dev/null || break
  if [[ -t 1 ]]; then
    if ((i % 2 == 1)); then
      render_status_dot on "Java control plane"
    else
      render_status_dot off "Java control plane"
    fi
  fi
  sleep 0.25
done
if [[ $ready != true ]]; then
  finish_status_dot "$red" "Java control plane ${red}failed${reset}"
  echo "Java API did not become ready at $api_url" >&2
  exit 1
fi
finish_status_dot "$green" "Java control plane ${green}ready${reset}"

echo
printf '%s  ✓ MiniDock is ready%s   STATUS: %sRunning%s   Running on Port: %s\n' \
  "$green" "$reset" "$green" "$reset" "$api_port"
if [[ -t 0 && -t 1 ]]; then
  echo
  MINIDOCK_REPO="$repo" "$repo/bin/minidock-ui" app "$api_url"
  exit 0
fi
printf '  %sNo interactive terminal; services are running without the dashboard.%s\n' "$muted" "$reset"

while kill -0 "$java_pid" 2>/dev/null && kill -0 "$go_sudo_pid" 2>/dev/null; do
  sleep 1
done
echo "A MiniDock service exited; shutting down the remaining service." >&2
exit 1

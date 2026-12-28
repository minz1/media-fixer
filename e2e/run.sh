#!/usr/bin/env bash
set -euo pipefail

mode=${1:?usage: run.sh walk | shots <outdir>}
here=$(cd "$(dirname "$0")" && pwd)
root=$(dirname "$here")
export E2E_PORT=${E2E_PORT:-18080}
export E2E_SONARR_PORT=${E2E_SONARR_PORT:-18989}
export E2E_RADARR_PORT=${E2E_RADARR_PORT:-18878}
cd "$root"

if [[ "$E2E_PORT" == "$E2E_SONARR_PORT" || "$E2E_PORT" == "$E2E_RADARR_PORT" || "$E2E_SONARR_PORT" == "$E2E_RADARR_PORT" ]]; then
	echo "E2E_PORT, E2E_SONARR_PORT and E2E_RADARR_PORT must be distinct" >&2
	exit 1
fi

for port in "$E2E_PORT" "$E2E_SONARR_PORT" "$E2E_RADARR_PORT"; do
	if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
		echo "port $port is in use; set E2E_PORT, E2E_SONARR_PORT and E2E_RADARR_PORT to free ports" >&2
		exit 1
	fi
done

state=$(mktemp -d "${TMPDIR:-/tmp}/mendarr-e2e.XXXXXX")
export E2E_STATE_DIR=$state

pids=()
cleanup() {
	if ((${#pids[@]})); then
		kill "${pids[@]}" 2>/dev/null || true
		wait "${pids[@]}" 2>/dev/null || true
	fi
	rm -rf "$state"
}
trap cleanup EXIT

cat >"$state/config.toml" <<TOML
[server]
addr = "127.0.0.1:$E2E_PORT"
base_url = "/media"
[db]
path = "$state/mf.db"
[discord]
token = "dummy"
guild_id = "1"
owner_id = "1"
[llm]
base_url = "http://127.0.0.1:9/v1"
api_key = "dummy"
model = "dummy"
[sonarr]
url = "http://127.0.0.1:$E2E_SONARR_PORT"
api_key = "dummy"
[radarr]
url = "http://127.0.0.1:$E2E_RADARR_PORT"
api_key = "dummy"
TOML

go build -o "$state/mendarr" .
go run ./e2e/seed -db "$state/mf.db" >"$state/seed.json"

fixtures=$root/internal/sweep/testdata
python3 -I "$here/fakearr.py" "$E2E_SONARR_PORT" sonarr "$fixtures" 2>"$state/sonarr.log" &
sonarr_pid=$!
pids+=("$sonarr_pid")
python3 -I "$here/fakearr.py" "$E2E_RADARR_PORT" radarr "$fixtures" 2>"$state/radarr.log" &
radarr_pid=$!
pids+=("$radarr_pid")

wait_http() {
	local url=$1 pid=$2 name=$3
	for _ in $(seq 100); do
		curl -fs -o /dev/null "$url" && return 0
		if ! kill -0 "$pid" 2>/dev/null; then
			echo "$name exited before becoming ready" >&2
			return 1
		fi
		sleep 0.2
	done
	echo "$name did not start ($url)" >&2
	return 1
}

wait_http "http://127.0.0.1:$E2E_SONARR_PORT/_writes" "$sonarr_pid" "fake sonarr"
wait_http "http://127.0.0.1:$E2E_RADARR_PORT/_writes" "$radarr_pid" "fake radarr"

"$state/mendarr" -config "$state/config.toml" >"$state/server.log" 2>&1 &
server_pid=$!
pids+=("$server_pid")
wait_http "http://127.0.0.1:$E2E_PORT/media/" "$server_pid" "mendarr"

# Seeded after startup recovery, which would rerun an investigating row against the dead fake LLM.
go run ./e2e/seed -db "$state/mf.db" -late >"$state/seed-late.json"

case $mode in
walk) python3 "$here/walk.py" ;;
shots) python3 "$here/shots.py" "${2:?outdir}" ;;
*) echo "unknown mode $mode" >&2; exit 2 ;;
esac

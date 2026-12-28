#!/usr/bin/env bash
set -euo pipefail

mode=${1:?usage: run.sh walk | shots <outdir>}
here=$(cd "$(dirname "$0")" && pwd)
root=$(dirname "$here")
state=$here/state
export E2E_PORT=${E2E_PORT:-18080}
export E2E_SONARR_PORT=${E2E_SONARR_PORT:-18989}
export E2E_RADARR_PORT=${E2E_RADARR_PORT:-18878}
cd "$root"

for port in "$E2E_PORT" "$E2E_SONARR_PORT" "$E2E_RADARR_PORT"; do
	if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
		echo "port $port is in use; set E2E_PORT, E2E_SONARR_PORT and E2E_RADARR_PORT to free ports" >&2
		exit 1
	fi
done

rm -rf "$state"
mkdir -p "$state"

pids=()
cleanup() {
	((${#pids[@]})) && kill "${pids[@]}" 2>/dev/null || true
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
pids+=($!)
python3 -I "$here/fakearr.py" "$E2E_RADARR_PORT" radarr "$fixtures" 2>"$state/radarr.log" &
pids+=($!)
"$state/mendarr" -config "$state/config.toml" >"$state/server.log" 2>&1 &
pids+=($!)

for _ in $(seq 100); do
	curl -fs -o /dev/null http://127.0.0.1:$E2E_PORT/media/ && break
	sleep 0.2
done
curl -fs -o /dev/null http://127.0.0.1:$E2E_PORT/media/ || { echo "server did not start" >&2; exit 1; }

# Seeded after startup recovery, which would rerun an investigating row against the dead fake LLM.
go run ./e2e/seed -db "$state/mf.db" -late >"$state/seed-late.json"

case $mode in
walk) python3 "$here/walk.py" ;;
shots) python3 "$here/shots.py" "${2:?outdir}" ;;
*) echo "unknown mode $mode" >&2; exit 2 ;;
esac

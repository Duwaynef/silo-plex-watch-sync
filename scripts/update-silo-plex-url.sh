#!/usr/bin/env bash
set -euo pipefail

# Update one Plex webhook connection in the bundled PostgreSQL database of
# Silo's omnibus container. This script is intended to run on the Docker VM.

readonly target_url="http://plex:32400"
container_name="${SILO_CONTAINER:-silo}"

usage() {
  cat <<'EOF'
Usage:
  ./scripts/update-silo-plex-url.sh --list
  ./scripts/update-silo-plex-url.sh <connection-uuid>

Updates only the selected Plex webhook connection in the PostgreSQL database
inside the Silo omnibus container (default container name: silo).

Set SILO_CONTAINER if your container has another name. The script creates a
full database backup in the current directory before changing the URL.
EOF
}

if [[ $# -eq 1 && ( "$1" == "-h" || "$1" == "--help" ) ]]; then
  usage
  exit 0
fi
list_only=false
if [[ $# -eq 1 && "$1" == "--list" ]]; then
  list_only=true
elif [[ $# -ne 1 ]]; then
  usage
  exit 2
fi

connection_id=""
if [[ "$list_only" == false ]]; then
  connection_id="$1"
fi
if [[ "$list_only" == false && ! "$connection_id" =~ ^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$ ]]; then
  echo "Error: connection ID must be a UUID." >&2
  exit 2
fi

if ! command -v docker >/dev/null 2>&1; then
  echo "Error: docker is not installed or is not in PATH." >&2
  exit 1
fi

if ! docker inspect "$container_name" >/dev/null 2>&1; then
  echo "Error: Docker container '$container_name' was not found." >&2
  exit 1
fi

# The omnibus image injects DATABASE_URL through s6; docker exec does not load
# it automatically. Run PostgreSQL tools as the image's silo account.
run_psql() {
  docker exec "$container_name" \
    /command/s6-envdir /run/s6/container_environment \
    /command/s6-setuidgid silo \
    /bin/sh -c 'exec psql "$DATABASE_URL" -X -v ON_ERROR_STOP=1 "$@"' \
    sh "$@"
}

if [[ "$list_only" == true ]]; then
  run_psql -P pager=off -c "SELECT id, server_name, base_url FROM public.webhook_sync_connections WHERE provider = 'plex' ORDER BY created_at;"
  exit 0
fi

connection_count="$(run_psql -tA \
  -c "SELECT count(*) FROM public.webhook_sync_connections WHERE id = '$connection_id'::uuid AND provider = 'plex';" \
  | tr -d '[:space:]')"

if [[ "$connection_count" != "1" ]]; then
  echo "Error: expected exactly one Plex webhook connection with ID '$connection_id'; found $connection_count." >&2
  echo "Plex connection IDs (ID, server name, current URL):" >&2
  run_psql -P pager=off -c "SELECT id, server_name, base_url FROM public.webhook_sync_connections WHERE provider = 'plex' ORDER BY created_at;" >&2
  exit 1
fi

echo "Selected Plex webhook connection:"
run_psql -P pager=off \
  -c "SELECT id, server_name, base_url AS current_url FROM public.webhook_sync_connections WHERE id = '$connection_id'::uuid AND provider = 'plex';"
echo "New URL: $target_url"
read -r -p "Create a database backup and update this connection? [y/N] " answer
if [[ ! "$answer" =~ ^[Yy]$ ]]; then
  echo "Cancelled; no changes made."
  exit 0
fi

umask 077
backup_file="silo-db-before-plex-url-update-$(date -u +%Y%m%dT%H%M%SZ).dump"
if ! docker exec "$container_name" \
  /command/s6-envdir /run/s6/container_environment \
  /command/s6-setuidgid silo \
  /bin/sh -c 'exec pg_dump --format=custom "$DATABASE_URL"' >"$backup_file"; then
  rm -f "$backup_file"
  echo "Error: database backup failed; no URL change was attempted." >&2
  exit 1
fi
echo "Database backup written to: $backup_file"

run_psql \
  -c "UPDATE public.webhook_sync_connections SET base_url = '$target_url', updated_at = NOW() WHERE id = '$connection_id'::uuid AND provider = 'plex' RETURNING id, server_name, base_url;"

echo "Updated. The webhook secret and user mappings were not changed."

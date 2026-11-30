#!/usr/bin/env bash
# Controlled Plex experiment: which /:/scrobble parameters does PMS actually
# honor, and what does it persist? Run ONLY against a dedicated test server,
# test account and test media. Each step performs exactly one write and records
# the full before/after state (metadata, local PMS history, optional plex.tv
# Watch History) so HTTP 200 is never taken as proof.
#
# Required environment:
#   PLEX_URL          e.g. http://127.0.0.1:32400
#   PLEX_TOKEN        PMS token of the test account (never logged)
#   RATING_KEY        rating key of an UNWATCHED test movie/episode
#   ACCOUNT_ID        server-side account ID for /status/sessions/history/all
#                     (owner is 1)
# Optional:
#   PLEXTV_TOKEN, PLEX_UUID   also read plex.tv Watch History (Discover)
#   DISCOVER_KEY              Discover metadata ID of the same media
#   OUT_DIR                   evidence directory (default ./plex-probe-<ts>)
#
# Scenario (pass as first argument):
#   baseline      read state only
#   put-dated     PUT  /:/scrobble key+identifier+viewedAt=<5 years ago>
#   get-dated     GET  /:/scrobble key+identifier+viewedAt=<5 years ago>
#   put-plain     PUT  /:/scrobble key+identifier (no viewedAt)
#   put-unknown   PUT  /:/scrobble key+identifier+cwProbeUnknown=1
#   put-ratingkey PUT  /:/scrobble ratingKey+identifier+viewedAt (no key)
#   repeat-dated  repeat put-dated with the same viewedAt (idempotence)
#   unscrobble    PUT  /:/unscrobble key+identifier (reset between scenarios)
#
# Reset the item with `unscrobble` and confirm `baseline` shows viewCount=0
# before every write scenario. Do not chain writes without that check.
set -euo pipefail

: "${PLEX_URL:?}" "${PLEX_TOKEN:?}" "${RATING_KEY:?}" "${ACCOUNT_ID:?}"
scenario="${1:-baseline}"
OUT_DIR="${OUT_DIR:-./plex-probe-$(date -u +%Y%m%dT%H%M%SZ)}"
mkdir -p "$OUT_DIR"
VIEWED_AT="${VIEWED_AT:-$(( $(date -u +%s) - 5*365*86400 ))}"
CLIENT_ID="silo-plex-watch-sync-probe"

plex() { # method path [curl args...]
	local method="$1" path="$2"
	shift 2
	curl -sS -o /dev/stdout -w '\n__HTTP_STATUS__=%{http_code}\n' -X "$method" \
		-H "Accept: application/json" -H "X-Plex-Client-Identifier: $CLIENT_ID" \
		-H "X-Plex-Token: $PLEX_TOKEN" "$@" "$PLEX_URL$path"
}

snapshot() { # label
	local label="$1"
	plex GET "/library/metadata/$RATING_KEY" -G --data-urlencode includeGuids=1 >"$OUT_DIR/$label.metadata.json"
	plex GET "/status/sessions/history/all" -G \
		--data-urlencode "metadataItemID=$RATING_KEY" --data-urlencode "accountID=$ACCOUNT_ID" \
		--data-urlencode "sort=viewedAt:desc" \
		--data-urlencode "X-Plex-Container-Start=0" --data-urlencode "X-Plex-Container-Size=200" \
		>"$OUT_DIR/$label.pms-history.json"
	if [[ -n "${PLEXTV_TOKEN:-}" && -n "${PLEX_UUID:-}" ]]; then
		curl -sS -X POST https://community.plex.tv/api -H "Content-Type: application/json" \
			-H "Accept: application/json" -H "X-Plex-Client-Identifier: $CLIENT_ID" \
			-H "X-Plex-Token: $PLEXTV_TOKEN" \
			--data "$(printf '{"query":"query history($id: ID!) { user(id: $id) { watchHistory(first: 100) { nodes { id date metadataItem { id } } } } }","variables":{"id":"%s"}}' "$PLEX_UUID")" \
			>"$OUT_DIR/$label.plextv-history.json"
	fi
	python3 -I - "$OUT_DIR" "$label" "${DISCOVER_KEY:-}" <<'PY'
import json, sys, pathlib
out, label, discover_key = pathlib.Path(sys.argv[1]), sys.argv[2], sys.argv[3]
def load(name):
    p = out / f"{label}.{name}.json"
    if not p.exists():
        return None
    raw = p.read_text().rsplit("\n__HTTP_STATUS__=", 1)[0]
    try:
        return json.loads(raw)
    except ValueError:
        return None
meta = ((load("metadata") or {}).get("MediaContainer") or {}).get("Metadata") or [{}]
hist = ((load("pms-history") or {}).get("MediaContainer") or {}).get("Metadata") or []
summary = {
    "label": label,
    "viewCount": meta[0].get("viewCount", 0),
    "lastViewedAt": meta[0].get("lastViewedAt"),
    "viewOffset": meta[0].get("viewOffset"),
    "pms_history_rows": len(hist),
    "pms_history_viewedAt": sorted(r.get("viewedAt") for r in hist),
}
tv = load("plextv-history")
if tv is not None:
    nodes = (((tv.get("data") or {}).get("user") or {}).get("watchHistory") or {}).get("nodes") or []
    summary["plextv_rows_for_item"] = [n for n in nodes if not discover_key or (n.get("metadataItem") or {}).get("id") == discover_key]
(out / f"{label}.summary.json").write_text(json.dumps(summary, indent=2))
print(json.dumps(summary))
PY
}

write() { # method path query...
	local method="$1" path="$2"
	shift 2
	local args=()
	for kv in "$@"; do args+=(--data-urlencode "$kv"); done
	# Record the exact request without the token.
	printf '%s %s %s\n' "$method" "$path" "$*" >"$OUT_DIR/$scenario.request.txt"
	plex "$method" "$path" -G "${args[@]}" >"$OUT_DIR/$scenario.response.txt"
	grep -o '__HTTP_STATUS__=[0-9]*' "$OUT_DIR/$scenario.response.txt"
}

snapshot "$scenario.before"
case "$scenario" in
baseline) ;;
put-dated | repeat-dated) write PUT /:/scrobble "key=$RATING_KEY" identifier=com.plexapp.plugins.library "viewedAt=$VIEWED_AT" ;;
get-dated) write GET /:/scrobble "key=$RATING_KEY" identifier=com.plexapp.plugins.library "viewedAt=$VIEWED_AT" ;;
put-plain) write PUT /:/scrobble "key=$RATING_KEY" identifier=com.plexapp.plugins.library ;;
put-unknown) write PUT /:/scrobble "key=$RATING_KEY" identifier=com.plexapp.plugins.library cwProbeUnknown=1 ;;
put-ratingkey) write PUT /:/scrobble "ratingKey=$RATING_KEY" identifier=com.plexapp.plugins.library "viewedAt=$VIEWED_AT" ;;
unscrobble) write PUT /:/unscrobble "key=$RATING_KEY" identifier=com.plexapp.plugins.library ;;
*)
	echo "unknown scenario: $scenario" >&2
	exit 2
	;;
esac
if [[ "$scenario" != baseline ]]; then
	# Bounded convergence wait: PMS updates metadata asynchronously.
	for delay in 1 2 4 8; do
		sleep "$delay"
		snapshot "$scenario.after-${delay}s"
	done
	echo "requested viewedAt=$VIEWED_AT ($(date -u -d "@$VIEWED_AT" +%FT%TZ))"
fi
plex GET /identity >"$OUT_DIR/pms-identity.json"
echo "evidence: $OUT_DIR"

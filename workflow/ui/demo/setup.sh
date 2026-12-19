#!/usr/bin/env bash
# Demo des Browser-Editors (ADR-0039) mit der Rechnungsfreigabe.
#
# Legt in einer leeren Datenbank einen Mandanten an, dazu vier Personen, und
# veröffentlicht die Rechnungsfreigabe als Version 2: über einen Fall mit den
# Kriterien K1–K5 und den acht Szenarien des Beispiels. Eine Änderung im
# Diagramm übernimmt später beides, und die Engine prüft sie daran.
#
#   anna   author     schreibt die Szenarien
#   ben    author     ändert im Diagramm und schlägt vor
#   petra  publisher  bestätigt die Kriterien und veröffentlicht
#   fiona  finance    gibt Rechnungen über dem Limit frei
#
# Aufruf (im Ordner workflow/):
#
#   WORKFLOW_DATABASE_URL=postgres://… ui/demo/setup.sh
#
# Danach läuft der Server im Vordergrund (Strg+C beendet ihn), der Editor
# unter http://localhost:8080/ui/. Die Tokens stehen in $STATE/tokens.env.
# Ein zweiter Aufruf findet diese Datei, baut neu und startet nur den Server
# (der Stand in der Datenbank bleibt). Für eine frische Demo: eine leere
# Datenbank und $STATE löschen.
#
# Umgebung: WORKFLOW_DATABASE_URL (Pflicht), LISTEN (Default 127.0.0.1:8080),
# STATE (Default ui/demo/.state), OPENAI_API_KEY (für echte Agent-Läufe; ohne
# Schlüssel startet der Server mit einem Platzhalter, die Demo der Änderungen
# braucht kein Modell).
set -euo pipefail

: "${WORKFLOW_DATABASE_URL:?WORKFLOW_DATABASE_URL fehlt}"
LISTEN=${LISTEN:-127.0.0.1:8080} # die Tokens gehen im Klartext über HTTP: nur lokal
STATE=${STATE:-ui/demo/.state}
EX=examples/rechnungsfreigabe
PORT=${LISTEN##*:}
BASE=http://localhost:${PORT}

cd "$(dirname "$0")/../.."
mkdir -p "$STATE"
BIN=$STATE/rechnungsfreigabe

echo "== Binary bauen"
go build -o "$BIN" ./$EX/cmd/rechnungsfreigabe
export OPENAI_API_KEY=${OPENAI_API_KEY:-demo-ohne-modell}

if [ -f "$STATE/tokens.env" ]; then
	echo "== $STATE/tokens.env gefunden: nur der Server ($BASE/ui/)"
	exec "$BIN" serve --role=all --listen "$LISTEN" --ui
fi

echo "== Schema"
"$BIN" migrate

echo "== Mandant und Personen"
# Erst in eine Variable: so bricht set -e ab, wenn der Befehl scheitert.
OUT=$("$BIN" tenant create --name demo)
TENANT_id=$(sed -n 's/^id=//p' <<<"$OUT")
TENANT_token=$(sed -n 's/^token=//p' <<<"$OUT")
[ -n "$TENANT_id" ] && [ -n "$TENANT_token" ] || { echo "tenant create gab keine id und keinen token aus" >&2; exit 1; }
principal() {
	local out tok
	out=$("$BIN" principal create --tenant "$TENANT_id" --name "$1" --roles "$2")
	tok=$(sed -n 's/^token=//p' <<<"$out")
	[ -n "$tok" ] || { echo "principal $1: kein token" >&2; exit 1; }
	printf '%s' "$tok"
}
ANNA=$(principal anna author)
BEN=$(principal ben author)
PETRA=$(principal petra publisher)
FIONA=$(principal fiona finance)
# Die Datei entsteht nur für den Eigentümer lesbar und kommt erst nach dem
# Veröffentlichen an ihren Platz: ihr Dasein heißt „fertig eingerichtet“.
TOKENS_TMP=$STATE/tokens.env.partial
(umask 077 && cat > "$TOKENS_TMP") <<EOF
TENANT_ID=$TENANT_id
TENANT_TOKEN=$TENANT_token
ANNA=$ANNA
BEN=$BEN
PETRA=$PETRA
FIONA=$FIONA
EOF

echo "== Version 1"
"$BIN" definition put --tenant "$TENANT_id" --file $EX/klassifizieren.json
"$BIN" definition put --tenant "$TENANT_id" --file $EX/anschreiben.json
"$BIN" definition put --tenant "$TENANT_id" --file $EX/rechnungsfreigabe.json

echo "== Server"
"$BIN" serve --role=all --listen "$LISTEN" --ui &
SERVER=$!
trap 'kill $SERVER 2>/dev/null || true' EXIT INT TERM
for _ in $(seq 1 100); do
	curl -fsS "$BASE/healthz" >/dev/null 2>&1 && break
	sleep 0.2
done
curl -fsS "$BASE/healthz" >/dev/null || { echo "der Server antwortet nicht auf $BASE" >&2; exit 1; }

call() { # call TOKEN METHOD PATH [BODY]
	# Zufall statt Uhr: date +%N gibt es nicht überall, und ein Schlüssel zweimal
	# mit anderem Inhalt lehnt die Engine ab.
	curl -sS --fail-with-body -X "$2" "$BASE$3" -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
		-H "Idempotency-Key: demo-$(od -An -tx1 -N16 /dev/urandom | tr -d ' \n')" ${4:+--data-binary "$4"}
}

echo "== Fall für Version 2: Kriterien, Szenarien, Vorschlag"
CASE=$(call "$ANNA" POST /v1/authoring/cases "$(jq -n '{
	definition_id: "rechnungsfreigabe",
	intent: "Die Rechnungsfreigabe mit ihren Szenarien festhalten.",
	criteria: [
		"Über 10 000 EUR wird nie ohne Freigabe der Buchhaltung gebucht oder verschickt.",
		"Genau 10 000 EUR geht ohne Freigabe durch.",
		"Eine Ablehnung oder ein Fristablauf bucht nichts und verschickt nichts.",
		"Ohne Zahlung nach der Mahnfrist geht eine Erinnerung hinaus.",
		"Das Anschreiben hält den Versand nicht auf."
	],
	interface: {agents: ["klassifizieren", "anschreiben"], stages: ["prüfung", "rechnung", "versand", "zahlung"], roles: ["finance"], effects: ["notify"]}
}')")
CASE_ID=$(jq -r .id <<<"$CASE")
call "$PETRA" POST "/v1/authoring/cases/$CASE_ID/criteria/confirm" "$(jq -n --arg h "$(jq -r .criteria_hash <<<"$CASE")" '{hash: $h}')" >/dev/null
for f in $EX/scenarios/*.yaml; do
	call "$ANNA" POST "/v1/authoring/cases/$CASE_ID/scenarios" "$(jq -n --rawfile y "$f" '{scenario_yaml: $y}')" >/dev/null
done
DRAFT=$(jq --rawfile code $EX/workflow.js 'del(.code_file) + {code: $code}' $EX/rechnungsfreigabe.json)
P=$(call "$BEN" POST "/v1/authoring/cases/$CASE_ID/proposals" "$(jq -n --argjson d "$DRAFT" '{draft: $d}')")
P_ID=$(jq -r .id <<<"$P")
for _ in $(seq 1 300); do
	STATUS=$(call "$PETRA" GET "/v1/proposals/$P_ID" | jq -r .proposal.status)
	[ "$STATUS" != checking ] && break
	sleep 0.3
done
if [ "$STATUS" != ready ]; then
	echo "Der Vorschlag für Version 2 ist $STATUS, nicht ready." >&2
	exit 1
fi
call "$PETRA" POST "/v1/proposals/$P_ID/publish" '{}' >/dev/null
mv "$TOKENS_TMP" "$STATE/tokens.env"

cat <<EOF

Fertig: rechnungsfreigabe v2 ist veröffentlicht.

  Editor:  $BASE/ui/
  Tokens:  $STATE/tokens.env

Ablauf der Demo:
  1. Als ben anmelden, Rechnungsfreigabe öffnen, im Node "zahlung" die
     Mahnfrist 30d -> 45d ändern (oder LIMIT 10000 -> 15000), einreichen.
  2. In einem zweiten Fenster als petra: Fall öffnen, Kriterien bestätigen.
  3. Als ben: Vorschlagen. Die Engine prüft die acht Szenarien.
     45d wird "bereit", 15000 "blockiert" mit drei Rückschritten.
  4. Als petra: Vorlage lesen, veröffentlichen (oder ablehnen).

Strg+C beendet den Server.
EOF
wait $SERVER

# Browser-Editor (`workflow serve --ui`)

Der Editor zeigt einen Workflow als Blueprint (ADR-0038). Aus geänderten Werten
macht er typisierte Änderungen (ADR-0037) und führt sie durch den Fall bis zur
Veröffentlichung. Außerdem zeigt er den Live-Stand einer Instanz. Entscheidungen
und Grenzen stehen in [ADR-0039](../../docs/adr/0039-the-engine-serves-its-own-editor-same-origin-token-in-session-storage.md).

```sh
workflow serve --ui          # oder WORKFLOW_UI=1; nur Rollen all und server
# http://localhost:8080/ui/
```

Der Token geht mit jedem Aufruf mit. Außerhalb von localhost gehört der
Editor deshalb hinter TLS (ein Reverse-Proxy genügt), sonst liest ihn jeder im
Netz mit.

## Bedienung

- **Anmelden** mit einem Token aus `workflow principal create` (oder dem
  Mandanten-Token, dann nur lesen). Der Token bleibt im Tab
  (`sessionStorage`). „Abmelden“ löscht ihn, und eine Antwort 401 führt zurück
  zur Anmeldung.
- **Diagramm:** Jeder Abschnitt (`stage()`) ist ein Rahmen; die Rahmen stehen
  untereinander, darin läuft der Ablauf von links nach rechts. Die Eingabe und
  Werte, die mehrere Abschnitte lesen, stehen außerhalb der Rahmen. Rahmen
  lassen sich weder ziehen noch umbenennen.
- **Workflows:** Die Startseite listet die veröffentlichten Workflows, die
  offenen Fälle und ein Feld für eine Instanz-ID (Live-Stand).
- **Ändern** (Rolle `author`): Bedienbar sind nur Felder, die eine Bindung
  haben und nicht gesperrt sind; der Graph selbst bleibt gesperrt. Jede
  Abweichung vom Ausgangswert erscheint unter „Ausstehende Änderungen“.
  „Einreichen“ eröffnet einen Fall. Antwortet die Engine mit 409 (veraltete
  Basis), lädt der Editor die Ansicht neu.
- **Fall:** Er zeigt Kriterien, Szenarien (eine Autorin kann sie
  zurückziehen), Vorschläge und den Entwurf, an dem sich weiter ändern lässt.
  Eine Person mit `publisher` bestätigt die Kriterien. Nach der Bestätigung
  schlägt eine Person mit `author` vor; wer Szenarien geschrieben hat, darf das
  nicht.
- **Vorlage** (Vorschlag): Sie zeigt den Status (sie aktualisiert sich,
  solange die Engine prüft) und was blockiert. Dazu kommen die geänderten Werte,
  die Kriterien mit Abdeckung, die Szenarien mit ihrem Ablauf, Rückschritte
  gegenüber der veröffentlichten Version, Gegenproben (Mutanten), der Code-Diff
  und die Zeitleiste. Das Diagramm daneben zeigt die Abdeckung: Grau ist, was
  kein Szenario erreicht. Eine Person mit `publisher`, die nicht vorgeschlagen
  hat, veröffentlicht oder lehnt mit Grund ab.
- **Instanz:** Sie zeigt das Diagramm ihrer Version mit dem Stand aus
  `flowit-state`. Danach folgt sie dem Strom
  (`/v1/workflows/instances/{id}/flowit`, gelesen mit `fetch`, weil
  `EventSource` keinen Header senden kann).

Die Knöpfe richten sich nach den Rollen aus `GET /v1/me`. Entscheiden tut die
Engine; eine 403 wird zur Meldung.

## Dateien

| Datei | Inhalt |
| --- | --- |
| `ui.go` | `Handler`, `Mount`, `CSP`: nur `GET` und `HEAD`, strenge CSP, `nosniff`, kein Referrer, kein Framing, keine Verzeichnislisten |
| `static/index.html`, `app.css`, `app.js` | die Seite: ES2022 ohne Build-Schritt, das DOM nur über `createElement` und `textContent` |
| `static/vendor/flowit/` | Flowit als `dist` mit `LICENSE`, `SOURCE` (Commit) und `integrity.json` (sha384) |
| `ui_test.go` | Header, Methoden, Prüfsummen von Flowit, keine HTML-Senken und kein `eval` im UI-Code |
| `demo/setup.sh` | Demo-Daten der Rechnungsfreigabe und der Server mit `--ui` |
| `e2e/` | Playwright: drei Personen gegen eine laufende Engine |

## Flowit aktualisieren

Im Flowit-Repository auf dem gewünschten Commit oder Tag `npm run build`
ausführen. Dann `dist/flowit.iife.js`, `dist/flowit.css` und `LICENSE` nach
`static/vendor/flowit/` kopieren. Die beiden Einträge aus `dist/integrity.json`
kommen nach `integrity.json`, und `SOURCE` bekommt den neuen Commit.
`go test ./ui/` prüft danach, ob die Dateien zu den Prüfsummen passen.

## Demo

```sh
cd workflow
WORKFLOW_DATABASE_URL=postgres://…/leere-datenbank ui/demo/setup.sh
```

Das Skript baut das Binary der Rechnungsfreigabe und legt den Mandanten `demo`
an, dazu anna und ben (`author`), petra (`publisher`) und fiona (`finance`).
Dann veröffentlicht es Version 2 über einen Fall mit den Kriterien K1–K5 und
den acht Szenarien. Eine Änderung im Diagramm übernimmt beides. Die Tokens
stehen in `ui/demo/.state/tokens.env`, der Server läuft danach im Vordergrund.
Ein zweiter Aufruf startet nur den Server.

Ablauf: ben ändert im Node „Standard (??)“ die Mahnfrist von 30d auf 45d und
reicht ein. petra bestätigt im Fall die Kriterien, ben schlägt vor. Die Engine
prüft, der Vorschlag ist „bereit“, und petra veröffentlicht. Zum Vergleich: Mit
LIMIT 15000 statt 10000 wird der Vorschlag „blockiert“, mit drei Rückschritten.
Die Freigabe durch finance ist dann im Diagramm grau, weil kein Szenario sie
mehr erreicht.

## Browser-Tests

```sh
cd workflow/ui/e2e
npm ci
npx playwright install chromium   # einmal, falls der Browser fehlt
WORKFLOW_UI_URL=http://localhost:8080 npm test
```

Die Tests brauchen eine laufende Demo (`demo/setup.sh`) und lesen deren
`tokens.env` (anderer Ort: `WORKFLOW_UI_TOKENS`). Sie veröffentlichen eine neue
Version, ein zweiter Lauf schaltet die Mahnfrist zurück. Jede Seite muss ohne
CSP-Verstoß und ohne Fehler in der Konsole laufen. Die CI baut nur das
Go-Modul; diese Tests laufen lokal (ADR-0039).

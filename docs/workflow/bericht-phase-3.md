# Bericht: Phase 3, Blueprint-Sicht und Editor im Browser

Stand: 19.12.2026. Release: `workflow/v0.14.0`. Flowit: P56 und P57 gemergt
(Flowit #82, #83), Release 0.7.0 noch offen. Davor:
[Zwischenstand bis 3.4](bericht-phase-3-zwischenstand.md) (`workflow/v0.12.1`,
`workflow/v0.13.0`).

## Kurz

- **Ein Workflow ist im Browser lesbar und änderbar.** `workflow serve --ui`
  liefert unter `/ui/` einen Editor aus. Er zeigt den Workflow als Blueprint
  (ADR-0038) und macht aus geänderten Werten typisierte Änderungen
  (ADR-0037). Den Weg danach geht er ganz: Fall, Bestätigung, Vorschlag,
  Prüfung durch die Engine, Vorlage, Veröffentlichung. Den Stand einer
  laufenden Instanz zeigt er live.
- **Die Regeln stecken in der Engine, nicht im Editor.** Wer ändert, bestätigt
  nicht; wer Szenarien schreibt, schlägt nicht vor; wer vorschlägt,
  veröffentlicht nicht. Der Editor blendet aus, was die Engine ablehnen würde,
  und nennt den Grund. Eine 403 wird zur Meldung.
- **Flowit hat dafür bekommen** (Etappe 6, P56 und P57):
  - Felder mit Ausgangswert, Sperre und Hinweis
  - Pin-Beschreibungen
  - eine Nur-Lese-Regel, die Struktur und Werte getrennt sperrt
- **Abweichung:** Vendort ist Flowit `main` nach P57, nicht das Release 0.7.0.
  Alles, worauf der Editor baut, ist darin, und die Prüfsummen legen den Stand
  fest. Rahmen (FL-95) und kompakte Knoten (FL-96) fehlen bis 0.7.0.
- ADR-0038 und ADR-0039 stehen auf **Working**, Confidence Medium.

## Was gebaut wurde

| PR | Inhalt | Release |
| --- | --- | --- |
| #183 | Zwischenbericht, Roadmap 3.0 bis 3.4 | – |
| Flowit #82 (P56) | Felder mit `readonly`, `hint`, `initial`: Markierung geänderter Werte, Zähler am Knoten. Pin-`description` als Tooltip und `aria-description`. Demo mit dem Golden der Rechnungsfreigabe | Flowit `main` |
| Flowit #83 (P57) | Nur-Lese-Modus sperrt auch Felder, außer mit `blueprint({ valuesInReadonly: true })`; kein Reroute-Punkt im Nur-Lese-Modus; `layout({ allowReadonly })` mit Warnung `readonly` | Flowit `main` |
| #184 | `workflow/ui` und `serve --ui`; `GET /v1/authoring/cases/{id}/proposals`; Demo-Skript; Playwright mit drei Personen | v0.14.0 |

Die Oberfläche (`workflow/ui`):

- **Auslieferung:** `go:embed`, reines ES2022 ohne Build-Schritt. Nur `GET`
  und `HEAD`, strenge CSP ohne `'unsafe-inline'`, `nosniff`, kein Referrer,
  kein Framing, keine Verzeichnislisten. `/ui/` braucht keinen Token, `/v1`
  bleibt Bearer.
- **Anmeldung:** ein eingefügter Token in `sessionStorage`, als
  `Authorization` bei jedem Aufruf. Der Live-Strom wird mit `fetch` gelesen,
  weil `EventSource` keinen Header setzen kann.
- **Ansicht und Ändern:** Blueprint mit bedienbaren Feldern bei gesperrtem
  Graphen, „ausstehende Änderungen“ aus dem Vergleich mit `initial`,
  Einreichen als typisierte Änderung. Eine abgelehnte Änderung wird markiert,
  eine veraltete Basis lädt neu.
- **Fall:** Kriterien, Szenarien (übernommene zurückziehen), Entwurf
  weiter ändern, bestätigen, vorschlagen, schließen.
- **Vorlage:** Status (aktualisiert sich während der Prüfung), was vor dem
  Veröffentlichen zu lesen ist (erweiterte Rechte, Richtlinie, zurückgezogene
  Szenarien, laufende Instanzen, Proben), Blocker, Änderungen, Kriterien mit
  Abdeckung, Szenarien, Rückschritte, Gegenproben, Diff, Zeitleiste. Daneben
  der Entwurf mit der Abdeckung als Status: Grau ist, was kein Szenario
  erreicht.
- **Instanz:** das Diagramm ihrer Version mit `flowit-state`, dann der
  Live-Strom.

## Was die Reviews gefunden haben

Jeder PR wurde vor dem Merge von einer unabhängigen Opus-Instanz geprüft, mit
Proben statt nur Lesen. Gemergt wurde nur bei grüner CI und nachdem die
Befunde behoben waren.

- **Flowit P56:**
  - Das Token für die Markierung saß am Knoten und ließ sich vom Host nicht
    überschreiben.
  - Eine Checkbox mit dem Wert `"true"` erschien nicht angehakt.
  - Leerer Text gegen `null` galt als geändert.
  - Die Begründung zur Verzweigung im Plan stimmte nicht: Mit
    `maxConnections` 1 ersetzt eine neue Kante den einen Zweig.
- **Flowit P57:** kein Fehler im Code. Lücken in der Doku, und das Rezept
  verglich Werte anders als die Markierung am Feld.
- **#184:** Header, Pfade (Traversal, kodierte Schrägstriche, Listings), der
  Umgang mit dem Token und alle Feldnamen gegen die API waren in Ordnung. In
  `app.js` gab es echte Fehler:
  - `open_case` ist ein Flag und keine Id, der Link führte ins Leere.
  - Szenario-Namen wurden aus einem Objekt als Text gelesen, deshalb schlug
    Zurückziehen immer fehl.
  - Knöpfe erschienen, die die Engine ablehnt, etwa „Vorschlagen“ für die
    Autorin der Szenarien.
  - Außerhalb eines sicheren Kontexts fehlte `crypto.randomUUID`.
  - Jeder Klick bekam einen neuen Idempotenz-Schlüssel; nach einer verlorenen
    Antwort hätte ein zweiter Klick einen zweiten Fall eröffnet.
  - In der Vorlage fehlten erweiterte Rechte und Richtlinien-Änderungen.
  - Das Demo-Skript schrieb die Tokens, bevor die Einrichtung gelungen war
    und bevor die Rechte gesetzt waren.

  Alles ist im zweiten Commit behoben, jeweils mit einem Browser-, API- oder
  Unit-Test.

Mein eigener Fehler beim Bau: Ein `git add -A` hätte ein Test-Verzeichnis mit
Demo-Tokens mitgenommen. Auto mode hat den Commit blockiert. Die
`.gitignore` deckt jetzt jedes Zustands-Verzeichnis ab. Im Repository liegen
keine Tokens.

## Demo und Tests

- **Demo:** `workflow/ui/demo/setup.sh` richtet auf einer leeren Datenbank
  den Mandanten `demo` ein, dazu anna und ben (`author`), petra
  (`publisher`) und fiona (`finance`). Die Rechnungsfreigabe wird über einen
  Fall mit K1–K5 und den acht Szenarien als Version 2 veröffentlicht. Danach
  läuft der Server mit `--ui` auf 127.0.0.1. Der Ablauf steht in
  [`workflow/ui/README.md`](../../workflow/ui/README.md).
- **Browser-Tests** (`workflow/ui/e2e`, lokal nach ADR-0039), gegen eine frische
  Demo-Datenbank, 5 von 5 grün, jede Seite ohne CSP-Verstoß und ohne Fehler in
  der Konsole:
  - Felder sind nur für Autoren bedienbar, der Graph bleibt gesperrt.
  - LIMIT 15000 wird blockiert, mit drei Rückschritten; petra lehnt ab,
    ben schließt.
  - Mahnfrist 45d wird „bereit“, der Vorschlagende kann nicht veröffentlichen,
    petra veröffentlicht die nächste Version.
  - anna zieht ein Szenario zurück und kann nicht vorschlagen (mit Grund),
    petra bestätigt.
  - Eine Instanz zeigt ihren Stand und den Live-Strom.
- **Go:** `ui_test.go` prüft:
  - Header und Methoden
  - die Prüfsummen von Flowit
  - keine HTML-Senken, kein `eval`, keine Handler- oder URL-Attribute im
    UI-Code

  Dazu kommen `TestServeUI` (das Binary mit und ohne Flag) und die neue Route
  in `api`. `go test -race ./...` ist in `workflow/` grün.

## Abweichungen vom Fachkonzept

Die Einzelheiten stehen im Fachkonzept unter „Abweichungen und Entscheidungen
(Stand Phase 3.6)“.

- 3.5 und 3.6 kamen in einem PR (#184).
- Flowit kommt als Stand von `main`, nicht als Release (siehe oben).
- `GET /v1/authoring/cases/{id}/proposals` ist neu.
- Mit dem Mandanten-Token zeigt der Editor nur lesend. Die API erlaubt diesem
  Token weiter mehr.
- Eine Änderung im Diagramm eröffnet immer einen eigenen Fall.
- Der Editor zoomt auf einen lesbaren Ausschnitt statt auf das Gesamtbild.

## Flowit Etappe 7 (zur Einordnung)

In Flowit ist inzwischen P61 gemergt (Flowit #84). Das ist eine React-App mit
Go-Server über Connect RPC und dem Adapter `@mind-vm/flowit-react`.
`npm run check` in `web/` und die acht E2E-Tests der App laufen grün. Die
Bibliothek selbst (`src/`) ist unverändert, die vendorte Kopie bleibt also
gültig.

Für den Editor der Engine ändert das nichts. ADR-0039 hat sich bewusst
dagegen entschieden: kein Build-Schritt, keine zweite Auslieferung, gleiche
Version wie die Engine. Der Adapter ist aber genau der Weg, den ADR-0039 unter
„What would change our mind“ nennt. Braucht ein Produkt mehr als diesen
Editor (eigene Navigation, eigenes Branding, andere Daten), dann gehört die
Oberfläche in eine eigene App, und die könnte auf `flowit-react` aufbauen.

## Was offen ist

| Schritt | Inhalt | Auslöser |
| --- | --- | --- |
| Flowit P58 bis P60 | Rahmen per `parentId` (FL-95), kompakte Knoten (FL-96), Release 0.7.0 | nächster Schritt in Flowit |
| Flowit 0.7.0 vendorn | Kopie ersetzen, `SOURCE` auf den Tag, Rahmen in der Sicht (`parentId` je Abschnitt) | Flowit 0.7.0 |
| Freigabe einfügen | `add_approval` aus der Oberfläche (Rolle, Frist, Daten, Ablehnung) | Kundenwunsch |
| Quelltext beim Klick | Stelle im Code zu Knoten oder Pin, aufklappbar „für Fachleute“ | Kundenwunsch |
| Live-Strom | Wiederverbinden mit der letzten Ereignis-Id | ein Abbruch im Feld |
| Meldung am Feld | eine abgelehnte Änderung am Feld selbst, nicht nur in der Liste | mit der nächsten UI-Runde |
| Anmeldung | SSO oder OIDC statt eingefügtem Token | ein Mandant, der es verlangt |
| Lese-Recht | eigene Rolle für Diagramm, `/v1/me`, `/v1/workflows` | Kundenwunsch |
| goja-Enden | `a ++` mit Leerzeichen, Regex ohne `;` (ASCII, nicht behoben) | ein Fall im Feld |
| Offene Frage 2 (Phase 2) | Ausgabe-Schema, das den Prompt ändert | unverändert offen |

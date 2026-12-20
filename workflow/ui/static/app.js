// Workflow-Editor (ADR-0039). Ein Modul ohne Build-Schritt: das DOM entsteht nur
// über createElement und textContent, nie über HTML-Strings (CSP und
// ui_test.go). Jeder Aufruf trägt den Token als Authorization-Header; der Token
// liegt nur in sessionStorage dieses Tabs.

const TOKEN_KEY = 'workflow.token';
const main = document.getElementById('main');
const crumbs = document.getElementById('crumbs');
const who = document.getElementById('who');
const toastEl = document.getElementById('toast');

/** @type {{name:string, admin:boolean, roles:string[], tenant:{id:string,name:string}} | null} */
let me = null;
/** Aufräumen der aktuellen Ansicht (Flow, Polling, Stream). */
let cleanups = [];

// ---------- DOM ----------

function el(tag, attrs, ...children) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs ?? {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') n.className = v;
    else if (k === 'dataset') Object.assign(n.dataset, v);
    else if (k.startsWith('on') && typeof v === 'function') n.addEventListener(k.slice(2), v);
    else if (k === 'value' || k === 'disabled' || k === 'checked') n[k] = v;
    else n.setAttribute(k, v === true ? '' : String(v));
  }
  append(n, children);
  return n;
}

function append(n, children) {
  for (const c of children.flat(Infinity)) {
    if (c === undefined || c === null || c === false) continue;
    n.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
}

function pill(text, tone) {
  return el('span', { class: `pill ${tone ?? ''}` }, text);
}

function toast(text, bad) {
  toastEl.textContent = text;
  toastEl.className = bad ? 'toast bad' : 'toast';
  toastEl.hidden = false;
  clearTimeout(toast.t);
  toast.t = setTimeout(() => {
    toastEl.hidden = true;
  }, bad ? 8000 : 4000);
}

function setCrumbs(...parts) {
  const items = [el('a', { href: '#/' }, 'Workflows')];
  for (const p of parts) items.push(el('span', {}, '/'), p);
  crumbs.replaceChildren(...items);
}

function fmtTime(s) {
  if (!s) return '';
  const d = new Date(s);
  return Number.isNaN(d.getTime()) ? s : d.toLocaleString('de-DE');
}

// ---------- API ----------

class ApiError extends Error {
  constructor(status, body) {
    super(body?.error || `HTTP ${status}`);
    this.status = status;
    this.body = body;
  }
}

function token() {
  return sessionStorage.getItem(TOKEN_KEY) || '';
}

async function api(path, opts = {}) {
  const headers = { Authorization: `Bearer ${token()}` };
  if (opts.body !== undefined) headers['Content-Type'] = 'application/json';
  // Ein Schlüssel je beabsichtigter Aktion (Pfad und Inhalt), bis sie gelingt:
  // geht eine Antwort verloren, nachdem der Server festgeschrieben hat, wird der
  // zweite Klick dieselbe Aktion und kein zweiter Fall.
  const action = opts.idem ? `${path} ${JSON.stringify(opts.body ?? null)}` : '';
  if (opts.idem) headers['Idempotency-Key'] = keyFor(action);
  const res = await fetch(path, {
    method: opts.method || (opts.body !== undefined ? 'POST' : 'GET'),
    headers,
    body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
    signal: opts.signal,
  });
  const text = await res.text();
  let body = null;
  try {
    body = text ? JSON.parse(text) : null;
  } catch {
    body = { error: text };
  }
  if (res.status === 401 && !opts.noLogout) {
    logout('Der Token wurde abgelehnt. Bitte erneut anmelden.');
    throw new ApiError(401, body);
  }
  if (!res.ok) {
    // Eine Ablehnung hat nichts geschrieben: der nächste Versuch darf neu sein.
    if (opts.idem && res.status < 500) idemKeys.delete(action);
    throw new ApiError(res.status, body);
  }
  if (opts.idem) idemKeys.delete(action);
  return body;
}

const has = (role) => !!me && (me.roles.includes(role) || me.admin);
const isTenantToken = () => !!me && me.admin;
// Wer schreibt, entscheidet nicht: die Engine weist einen Principal mit author
// und publisher beim Bestätigen, Veröffentlichen und Ablehnen ab.
const decider = () => !!me && !me.admin && me.roles.includes('publisher') && !me.roles.includes('author');
const writer = () => !!me && !me.admin && me.roles.includes('author');

const idemKeys = new Map();
function keyFor(action) {
  let k = idemKeys.get(action);
  if (!k) {
    k = newKey();
    idemKeys.set(action, k);
  }
  return k;
}

// randomUUID gibt es nur im sicheren Kontext (https oder localhost); über
// http://<Rechner>:8080 fehlt es, getRandomValues nicht.
function newKey() {
  if (typeof crypto.randomUUID === 'function') return crypto.randomUUID();
  const b = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
}

function failMessage(e) {
  if (e instanceof ApiError) {
    if (e.status === 403) return `Nicht erlaubt: ${e.message}`;
    if (e.status === 409) return `Konflikt: ${e.message}`;
    return e.message;
  }
  return String(e?.message ?? e);
}

// ---------- Anmeldung ----------

function logout(reason) {
  sessionStorage.removeItem(TOKEN_KEY);
  me = null;
  who.replaceChildren();
  location.hash = '#/';
  route();
  if (reason) toast(reason, true);
}

function renderWho() {
  if (!me) {
    who.replaceChildren();
    return;
  }
  const roles = me.admin ? 'Mandanten-Token' : me.roles.join(', ') || 'keine Rollen';
  who.replaceChildren(
    el('span', { 'data-testid': 'who' }, me.admin ? me.tenant.name : me.name),
    el('span', { class: 'muted small' }, `(${roles})`),
    el('button', { type: 'button', onclick: () => logout() }, 'Abmelden'),
  );
}

function loginView(note) {
  setCrumbs();
  crumbs.replaceChildren();
  const input = el('textarea', {
    id: 'token',
    autocomplete: 'off',
    spellcheck: 'false',
    placeholder: 'Token eines Principals',
    'aria-label': 'Token',
  });
  const err = el('p', { class: 'notice bad', hidden: true, role: 'alert' });
  const form = el(
    'form',
    {
      class: 'card login',
      onsubmit: async (ev) => {
        ev.preventDefault();
        const t = input.value.trim().replace(/^token=/, '');
        if (!t) return;
        sessionStorage.setItem(TOKEN_KEY, t);
        try {
          me = await api('/v1/me', { noLogout: true });
          renderWho();
          route();
        } catch (e) {
          sessionStorage.removeItem(TOKEN_KEY);
          err.hidden = false;
          err.textContent = e instanceof ApiError && e.status === 401 ? 'Unbekannter Token.' : failMessage(e);
        }
      },
    },
    el('h1', {}, 'Anmelden'),
    el(
      'p',
      { class: 'muted' },
      'Den Token gibt `workflow principal create` aus. Er bleibt nur in diesem Tab (sessionStorage) und geht nur an diesen Server.',
    ),
    note ? el('p', { class: 'notice' }, note) : null,
    input,
    err,
    el('div', { class: 'row' }, el('button', { class: 'primary', type: 'submit' }, 'Anmelden')),
  );
  main.replaceChildren(form);
  input.focus();
}

// ---------- Blueprint ----------

const fieldValue = (kind, v) =>
  kind === 'number'
    ? v === null || v === '' || v === undefined
      ? null
      : Number(v)
    : kind === 'checkbox'
      ? v === true || v === 'true'
      : v === null || v === undefined
        ? ''
        : String(v);

function sameValue(kind, a, b) {
  const x = fieldValue(kind, a);
  const y = fieldValue(kind, b);
  return x === y || (Number.isNaN(x) && Number.isNaN(y));
}

/**
 * Hängt einen Blueprint in `host`. Mit `editable` lassen sich die Felder
 * ändern, der Graph selbst bleibt gesperrt (FL-94).
 */
async function mountBlueprint(host, envelope, { editable, onChange, focus } = {}) {
  const F = window.Flowit;
  if (!F) throw new Error('Flowit wurde nicht geladen.');
  const P = F.plugins;
  const { blueprint, definePinType } = P.blueprint;
  const pinTypes = [
    definePinType({ id: 'exec', label: 'Ablauf' }),
    definePinType({ id: 'any', label: 'Beliebig' }),
    definePinType({ id: 'boolean', label: 'Ja/Nein', shape: 'diamond' }),
    definePinType({ id: 'number', label: 'Zahl' }),
    definePinType({ id: 'string', label: 'Text' }),
    definePinType({ id: 'duration', label: 'Dauer', color: 'var(--warn)' }),
    definePinType({ id: 'object', label: 'Objekt', shape: 'square' }),
    definePinType({ id: 'array', label: 'Liste', shape: 'square' }),
  ];
  const flow = F.createFlow(host, {
    readonly: true,
    plugins: [
      blueprint({ pinTypes, reroute: false, valuesInReadonly: !!editable }),
      // Jeder Abschnitt ist ein Rahmen (type comment), seine Nodes zeigen per
      // parentId darauf: Rahmen untereinander, darin der Ablauf von links nach rechts.
      P.comment.comment(),
      P.layout.layout({ direction: 'LR', frameFlow: 'TB', allowReadonly: true }),
      P.controls.controls({ position: 'bottom-left', showLock: false }),
      P.minimap.minimap(),
      P.status.status(),
    ],
    nodes: envelope.blueprint.nodes,
    edges: envelope.blueprint.edges,
  });
  window.flow = flow;
  cleanups.push(() => {
    flow.destroy();
    if (window.flow === flow) window.flow = undefined;
  });
  if (onChange) flow.on('changes', () => onChange(pendingEdits(flow)));
  await flow.layout();
  frame(flow, focus, host);
  return flow;
}

/** Lesbarer Zoom statt alles winzig: die geänderten Nodes in die Mitte, sonst der Anfang des Ablaufs. */
const READABLE = 0.7;
function frame(flow, focus, host) {
  const ids = new Set(focus ?? []);
  // Rahmen (type comment) haben weder Bindung noch eine Id aus dem Diagramm;
  // sie fallen hier heraus, auch wenn eine Änderung sie einmal nennen sollte.
  const hit = flow
    .getNodes()
    .filter((n) => n.type !== 'comment' && (ids.has(n.id) || Object.values(n.data?.bind ?? {}).some((b) => ids.has(b.node))))
    .map((n) => n.id);
  if (hit.length) {
    flow.fitView({ nodes: hit, maxZoom: 0.9, padding: 0.35 });
    return;
  }
  flow.fitView({ padding: 0.08 });
  const v = flow.getViewport();
  if (v.zoom >= READABLE || !host) return;
  // Die Rahmen stehen untereinander: Der Ablauf beginnt oben links, dort
  // setzt die lesbare Ansicht an.
  const nodes = flow.getNodes();
  if (!nodes.length) return;
  const left = Math.min(...nodes.map((n) => n.position.x));
  const top = Math.min(...nodes.map((n) => n.position.y));
  flow.setViewport({ x: 32 - left * READABLE, y: 32 - top * READABLE, zoom: READABLE });
}

/** Die typisierten Edits, die sich aus geänderten Feldern ergeben. */
function pendingEdits(flow) {
  const out = [];
  for (const n of flow.getNodes()) {
    const d = n.data ?? {};
    for (const f of d.fields ?? []) {
      const bind = d.bind?.[f.pin];
      if (!bind || f.initial === undefined || f.readonly) continue;
      const v = d.values?.[f.pin];
      if (v === undefined || sameValue(f.kind, v, f.initial)) continue;
      out.push({
        op: bind.op,
        node: bind.node,
        value: fieldValue(f.kind, v),
        title: d.title ?? n.id,
        was: f.initial,
      });
    }
  }
  return out;
}

function legend() {
  return el(
    'div',
    { class: 'legend' },
    el('span', {}, el('span', { class: 'sw' }), 'Ablauf (exec)'),
    el('span', {}, el('span', { class: 'sw data' }), 'Daten'),
    el('span', { class: 'muted' }, 'Gelb umrandet: geänderter Wert. Graue Felder sind gesperrt, der Tooltip nennt den Grund.'),
  );
}

function changesList(edits, onRemove) {
  if (!edits.length) return el('p', { class: 'muted', 'data-testid': 'no-changes' }, 'Keine Änderungen.');
  return el(
    'ul',
    { class: 'plain', 'data-testid': 'changes' },
    edits.map((e, i) =>
      el(
        'li',
        { class: 'change', dataset: { op: e.op, node: e.node } },
        el('span', {}, el('strong', {}, e.title), ': ', String(e.was), ' → ', String(e.value ?? '(leer)')),
        e.err ? el('span', { class: 'err' }, e.err) : null,
        onRemove ? el('button', { type: 'button', class: 'small', onclick: () => onRemove(i) }, 'Zurück') : null,
      ),
    ),
  );
}

function resetField(flow, edit) {
  for (const n of flow.getNodes()) {
    const d = n.data ?? {};
    for (const f of d.fields ?? []) {
      const b = d.bind?.[f.pin];
      if (b && b.node === edit.node && b.op === edit.op) {
        flow.updateNodeData(n.id, { values: { ...d.values, [f.pin]: f.initial } });
      }
    }
  }
}

function warningsOf(env) {
  const w = env?.meta?.warnings ?? [];
  if (!w.length) return null;
  return el(
    'details',
    {},
    el('summary', {}, `${w.length} Hinweis${w.length === 1 ? '' : 'e'} zum Diagramm`),
    el('ul', {}, w.map((x) => el('li', { class: 'small' }, typeof x === 'string' ? x : x.message ?? JSON.stringify(x)))),
  );
}

// ---------- Startseite ----------

async function homeView() {
  setCrumbs();
  const wfBody = el('tbody', {}, el('tr', {}, el('td', { colspan: 4, class: 'muted' }, 'Lädt …')));
  const caseBody = el('tbody', {}, el('tr', {}, el('td', { colspan: 5, class: 'muted' }, 'Lädt …')));
  const inst = el('input', { id: 'instance-id', placeholder: 'Instanz-ID', 'aria-label': 'Instanz-ID', size: 40 });
  main.replaceChildren(
    isTenantToken()
      ? el(
          'p',
          { class: 'notice' },
          'Angemeldet mit dem Mandanten-Token: Lesen geht, ändern, bestätigen und veröffentlichen nur mit dem Token eines Principals.',
        )
      : null,
    el(
      'section',
      { class: 'card' },
      el('h1', {}, 'Workflows'),
      el(
        'table',
        { 'data-testid': 'workflows' },
        el('thead', {}, el('tr', {}, el('th', {}, 'Workflow'), el('th', {}, 'Version'), el('th', {}, 'Veröffentlicht'), el('th', {}, 'Offener Fall'))),
        wfBody,
      ),
    ),
    el(
      'section',
      { class: 'card' },
      el('h2', {}, 'Offene Fälle'),
      el(
        'table',
        { 'data-testid': 'cases' },
        el('thead', {}, el('tr', {}, el('th', {}, 'Fall'), el('th', {}, 'Workflow'), el('th', {}, 'Status'), el('th', {}, 'Absicht'), el('th', {}, 'Eröffnet von'))),
        caseBody,
      ),
    ),
    el(
      'section',
      { class: 'card' },
      el('h2', {}, 'Instanz live ansehen'),
      el(
        'form',
        {
          class: 'row',
          onsubmit: (ev) => {
            ev.preventDefault();
            const id = inst.value.trim();
            if (id) location.hash = `#/instance/${encodeURIComponent(id)}`;
          },
        },
        inst,
        el('button', { type: 'submit' }, 'Öffnen'),
      ),
    ),
  );
  try {
    const { workflows } = await api('/v1/workflows');
    wfBody.replaceChildren(
      ...(workflows.length
        ? workflows.map((w) =>
            el(
              'tr',
              {},
              el('td', {}, el('a', { href: `#/wf/${encodeURIComponent(w.id)}` }, w.id), w.description ? el('div', { class: 'muted small' }, w.description) : null),
              el('td', {}, `v${w.version}`),
              el('td', {}, fmtTime(w.published_at)),
              el('td', {}, w.open_case ? el('a', { href: '#/cases' }, 'ja') : '—'),
            ),
          )
        : [el('tr', {}, el('td', { colspan: 4, class: 'muted' }, 'Noch kein Workflow veröffentlicht.'))]),
    );
  } catch (e) {
    wfBody.replaceChildren(el('tr', {}, el('td', { colspan: 4, class: 'notice bad' }, failMessage(e))));
  }
  try {
    const { cases } = await api('/v1/authoring/cases');
    const open = cases.filter((c) => c.status !== 'closed');
    caseBody.replaceChildren(
      ...(open.length
        ? open.map((c) =>
            el(
              'tr',
              {},
              el('td', {}, el('a', { href: `#/case/${encodeURIComponent(c.id)}` }, c.id.slice(0, 8))),
              el('td', {}, c.definition_id),
              el('td', {}, caseStatus(c)),
              el('td', {}, c.intent),
              el('td', {}, c.opened_by),
            ),
          )
        : [el('tr', {}, el('td', { colspan: 5, class: 'muted' }, 'Keine offenen Fälle.'))]),
    );
  } catch (e) {
    caseBody.replaceChildren(el('tr', {}, el('td', { colspan: 5, class: 'muted' }, failMessage(e))));
  }
}

function caseStatus(c) {
  if (c.status === 'criteria') return pill('Kriterien offen', 'warn');
  if (c.status === 'confirmed') return pill('bestätigt', 'ok');
  if (c.status === 'closed') return pill('geschlossen');
  return pill(c.status);
}

// ---------- Workflow ----------

async function workflowView(id, version) {
  setCrumbs(el('span', {}, id));
  const q = version ? `&version=${encodeURIComponent(version)}` : '';
  const [env, list] = await Promise.all([
    api(`/v1/workflows/${encodeURIComponent(id)}/diagram?format=blueprint${q}`),
    api('/v1/workflows'),
  ]);
  const wf = list.workflows.find((w) => w.id === id);
  const canvas = el('div', { class: 'canvas', id: 'canvas' });
  const changesBox = el('div', {});
  const submit = el('button', { class: 'primary', type: 'button', disabled: true, 'data-testid': 'submit' }, 'Als Änderung einreichen');
  const editable = has('author') && !isTenantToken() && !version;
  let edits = [];
  let flow;
  const refresh = (next) => {
    edits = next;
    changesBox.replaceChildren(changesList(edits, (i) => resetField(flow, edits[i])));
    submit.disabled = !edits.length;
  };
  submit.addEventListener('click', async () => {
    submit.disabled = true;
    try {
      const res = await api(`/v1/workflows/${encodeURIComponent(id)}/edits`, {
        body: {
          base_version: env.meta.version,
          code_hash: env.meta.code_hash,
          edits: edits.map(({ op, node, value }) => ({ op, node, value })),
        },
        idem: true,
      });
      toast(nextText(res.next) || 'Änderung eingereicht.');
      location.hash = `#/case/${encodeURIComponent(res.case.id)}`;
    } catch (e) {
      if (e instanceof ApiError && e.status === 422 && typeof e.body?.index === 'number') {
        edits[e.body.index].err = e.message;
        refresh(edits);
      }
      if (e instanceof ApiError && e.status === 409) {
        // Eine andere Basis ist eine andere Änderung: neu laden, neu eingeben.
        toast(`${failMessage(e)} Die Ansicht wurde neu geladen; bitte die Änderung erneut eingeben.`, true);
        route();
        return;
      }
      toast(failMessage(e), true);
      submit.disabled = !edits.length;
    }
  });
  main.replaceChildren(
    el(
      'div',
      { class: 'split' },
      canvas,
      el(
        'aside',
        { class: 'side' },
        el(
          'section',
          { class: 'card' },
          el('h1', {}, id),
          el('p', { class: 'muted small' }, `Version ${env.meta.version}`, wf?.description ? ` · ${wf.description}` : ''),
          wf?.open_case
            ? el('p', { class: 'notice' }, 'Zu diesem Workflow gibt es offene Fälle (', el('a', { href: '#/cases' }, 'Übersicht'), '). Eine Änderung hier eröffnet einen eigenen Fall.')
            : null,
          warningsOf(env),
        ),
        editable
          ? el(
              'section',
              { class: 'card' },
              el('h2', {}, 'Ausstehende Änderungen'),
              changesBox,
              el('div', { class: 'row' }, submit),
              el('p', { class: 'muted small' }, 'Einreichen eröffnet einen Fall. Eine Publisherin bestätigt die Kriterien, die Engine prüft den Vorschlag, eine zweite Person veröffentlicht.'),
            )
          : el('section', { class: 'card' }, el('p', { class: 'muted' }, version ? 'Ältere Version: nur lesen.' : 'Ändern dürfen nur Principals mit der Rolle author.')),
        el('section', { class: 'card' }, el('h2', {}, 'Legende'), legend()),
      ),
    ),
  );
  refresh([]);
  flow = await mountBlueprint(canvas, env, { editable, onChange: refresh });
  document.body.dataset.ready = '1';
}

function nextText(next) {
  const map = {
    confirm: 'Der Fall wartet auf die Bestätigung der Kriterien durch eine Publisherin.',
    scenarios: 'Der Fall braucht noch Szenarien einer anderen Autorin.',
    propose: 'Der Entwurf kann vorgeschlagen werden.',
    check: 'Der Vorschlag wird geprüft.',
  };
  return map[next] ?? (next ? `Nächster Schritt: ${next}` : '');
}

// ---------- Fall ----------

async function caseView(id) {
  setCrumbs(el('span', {}, `Fall ${id.slice(0, 8)}`));
  const c = await api(`/v1/authoring/cases/${encodeURIComponent(id)}`);
  setCrumbs(el('a', { href: `#/wf/${encodeURIComponent(c.definition_id)}` }, c.definition_id), el('span', {}, `Fall ${id.slice(0, 8)}`));
  let proposals = [];
  try {
    proposals = (await api(`/v1/authoring/cases/${encodeURIComponent(id)}/proposals`)).proposals ?? [];
  } catch {
    // Nur Autorinnen und Publisher sehen Vorschläge.
  }
  const diagramCase = c.origin === 'diagram';
  const open = c.status !== 'closed';
  const canvas = diagramCase ? el('div', { class: 'canvas', id: 'canvas' }) : null;
  const side = el('aside', { class: 'side' });
  const reload = () => route();

  const actions = el('div', { class: 'row' });
  const reasons = el('ul', { class: 'plain muted small', 'data-testid': 'why-not' });
  const why = (text) => reasons.append(el('li', {}, text));
  const wroteScenario = (c.scenarios ?? []).some((s) => s.by === me.name);
  const shaped = c.opened_by === me.name || (c.withdrawn ?? []).some((w) => w.by === me.name);
  if (open && c.status === 'criteria' && decider() && shaped) why('Bestätigen: Wer den Fall eröffnet oder Szenarien zurückgezogen hat, bestätigt nicht.');
  if (open && c.status === 'criteria' && decider() && !shaped) {
    actions.append(
      el(
        'button',
        {
          class: 'primary',
          type: 'button',
          'data-testid': 'confirm',
          onclick: async (ev) => {
            ev.target.disabled = true;
            try {
              await api(`/v1/authoring/cases/${encodeURIComponent(id)}/criteria/confirm`, { body: { hash: c.criteria_hash }, idem: true });
              toast('Kriterien bestätigt.');
              reload();
            } catch (e) {
              toast(failMessage(e), true);
              ev.target.disabled = false;
            }
          },
        },
        'Kriterien bestätigen',
      ),
    );
  }
  let draftHash = '';
  if (open && diagramCase && writer() && wroteScenario) why('Vorschlagen: Wer Szenarien des Falls geschrieben hat, schlägt nicht vor.');
  if (open && diagramCase && writer() && !wroteScenario) {
    actions.append(
      el(
        'button',
        {
          type: 'button',
          class: c.status === 'confirmed' ? 'primary' : '',
          'data-testid': 'propose',
          disabled: true, // erst wenn der Entwurf geladen ist (code_hash)
          title: c.status !== 'confirmed' ? 'Erst nach der Bestätigung der Kriterien' : undefined,
          onclick: async (ev) => {
            ev.target.disabled = true;
            try {
              const p = await api(`/v1/authoring/cases/${encodeURIComponent(id)}/edits/propose`, { body: { code_hash: draftHash }, idem: true });
              toast('Vorschlag eingereicht, die Engine prüft.');
              location.hash = `#/proposal/${encodeURIComponent(p.id)}`;
            } catch (e) {
              toast(failMessage(e), true);
              ev.target.disabled = false;
            }
          },
        },
        'Vorschlagen',
      ),
    );
  }
  if (open && !isTenantToken() && (me.roles.includes('publisher') || c.opened_by === me.name)) {
    actions.append(
      el(
        'button',
        {
          type: 'button',
          class: 'danger',
          onclick: async (ev) => {
            if (!confirm('Fall schließen? Der Entwurf wird verworfen.')) return;
            ev.target.disabled = true;
            try {
              await api(`/v1/authoring/cases/${encodeURIComponent(id)}/close`, { body: {}, idem: true });
              toast('Fall geschlossen.');
              reload();
            } catch (e) {
              toast(failMessage(e), true);
              ev.target.disabled = false;
            }
          },
        },
        'Fall schließen',
      ),
    );
  }

  side.append(
    el(
      'section',
      { class: 'card' },
      intentBlock(c.intent, `Fall ${id.slice(0, 8)}`),
      el('p', { class: 'row small' }, caseStatus(c), el('span', { class: 'muted' }, `Basis v${c.base_version} · eröffnet von ${c.opened_by}`), c.confirmed_by ? el('span', { class: 'muted' }, `· bestätigt von ${c.confirmed_by}`) : null),
      actions,
      reasons,
    ),
  );

  side.append(
    el(
      'section',
      { class: 'card', 'data-testid': 'criteria' },
      el('h2', {}, 'Kriterien'),
      c.criteria?.length
        ? el(
            'ol',
            {},
            c.criteria.map((k) => el('li', {}, el('strong', {}, k.id), ' ', k.text, k.added_after_freeze ? el('span', { class: 'muted small' }, ` (nachgetragen von ${k.added_by})`) : null)),
          )
        : el('p', { class: 'muted' }, 'Keine Kriterien.'),
    ),
  );

  const scen = c.scenarios ?? [];
  const withdrawn = c.withdrawn ?? [];
  // Zurückziehen nimmt die Engine nur für übernommene Szenarien, solange die Kriterien offen sind.
  const canWithdraw = open && c.status === 'criteria' && writer();
  side.append(
    el(
      'section',
      { class: 'card', 'data-testid': 'scenarios' },
      el('h2', {}, `Szenarien (${scen.length})`),
      scen.length
        ? el(
            'ul',
            { class: 'plain' },
            scen.map((s) => {
              const name = s.scenario?.name ?? '(ohne Namen)';
              return el(
                'li',
                { class: 'change' },
                el('span', {}, name, el('span', { class: 'muted small' }, ` · ${s.by}${s.carried ? ', übernommen' : ''}`)),
                canWithdraw && s.carried
                  ? el(
                      'button',
                      {
                        type: 'button',
                        class: 'small',
                        onclick: async (ev) => {
                          ev.target.disabled = true;
                          try {
                            await api(`/v1/authoring/cases/${encodeURIComponent(id)}/scenarios/withdraw`, { body: { names: [name] }, idem: true });
                            toast(`Szenario „${name}“ zurückgezogen.`);
                            reload();
                          } catch (e) {
                            toast(failMessage(e), true);
                            ev.target.disabled = false;
                          }
                        },
                      },
                      'Zurückziehen',
                    )
                  : null,
              );
            }),
          )
        : el('p', { class: 'muted' }, 'Noch keine Szenarien.'),
      withdrawn.length
        ? el('p', { class: 'small' }, 'Zurückgezogen: ', withdrawn.map((w) => `${w.name} (${w.by})`).join(', '))
        : null,
    ),
  );

  side.append(
    el(
      'section',
      { class: 'card', 'data-testid': 'proposals' },
      el('h2', {}, 'Vorschläge'),
      proposals.length
        ? el(
            'ul',
            { class: 'plain' },
            proposals.map((p) =>
              el('li', { class: 'change' }, el('a', { href: `#/proposal/${encodeURIComponent(p.id)}` }, `Revision ${p.revision}`), el('span', {}, proposalPill(p.status)), el('span', { class: 'muted small' }, p.proposed_by)),
            ),
          )
        : el('p', { class: 'muted' }, 'Noch kein Vorschlag.'),
    ),
  );

  main.replaceChildren(diagramCase ? el('div', { class: 'split' }, canvas, side) : el('div', { class: 'side' }, side));
  if (!diagramCase) {
    document.body.dataset.ready = '1';
    return;
  }

  const env = await api(`/v1/authoring/cases/${encodeURIComponent(id)}/diagram?format=blueprint`);
  draftHash = env.meta.code_hash;
  const proposeBtn = actions.querySelector('[data-testid="propose"]');
  if (proposeBtn && c.status === 'confirmed') proposeBtn.disabled = false;
  const editable = open && has('author') && !isTenantToken();
  const changesBox = el('div', {});
  const apply = el('button', { type: 'button', class: 'primary', disabled: true, 'data-testid': 'apply' }, 'Im Fall übernehmen');
  let edits = [];
  let flow;
  const refresh = (next) => {
    edits = next;
    changesBox.replaceChildren(changesList(edits, (i) => resetField(flow, edits[i])));
    apply.disabled = !edits.length;
  };
  apply.addEventListener('click', async () => {
    apply.disabled = true;
    try {
      const res = await api(`/v1/authoring/cases/${encodeURIComponent(id)}/edits`, {
        body: { code_hash: draftHash, edits: edits.map(({ op, node, value }) => ({ op, node, value })) },
        idem: true,
      });
      toast(nextText(res.next) || 'Änderung übernommen.');
      if (res.proposal) location.hash = `#/proposal/${encodeURIComponent(res.proposal.id)}`;
      else reload();
    } catch (e) {
      if (e instanceof ApiError && e.status === 422 && typeof e.body?.index === 'number') {
        edits[e.body.index].err = e.message;
        refresh(edits);
      }
      if (e instanceof ApiError && e.status === 409) {
        toast(`${failMessage(e)} Der Entwurf wurde neu geladen; bitte die Änderung erneut eingeben.`, true);
        route();
        return;
      }
      toast(failMessage(e), true);
      apply.disabled = !edits.length;
    }
  });
  side.insertBefore(
    el('section', { class: 'card' }, el('h2', {}, 'Entwurf'), warningsOf(env), editable ? [changesBox, el('div', { class: 'row' }, apply)] : el('p', { class: 'muted small' }, 'Der Entwurf des Falls, nur lesen.')),
    side.children[1],
  );
  refresh([]);
  flow = await mountBlueprint(canvas, env, { editable, onChange: refresh });
  document.body.dataset.ready = '1';
}

/** Die Absicht eines Falls: erste Zeile als Überschrift, die Zeilen mit „- “ als Liste. */
function intentBlock(text, fallback) {
  const lines = String(text ?? '').split('\n').map((l) => l.trim()).filter(Boolean);
  if (!lines.length) return el('h1', {}, fallback);
  const items = lines.slice(1).map((l) => l.replace(/^-\s*/, ''));
  return [el('h1', {}, lines[0].replace(/:$/, '')), items.length ? el('ul', { class: 'intent' }, items.map((l) => el('li', {}, l))) : null];
}

function proposalPill(s) {
  const map = {
    checking: ['wird geprüft', 'info'],
    ready: ['bereit', 'ok'],
    blocked: ['blockiert', 'bad'],
    published: ['veröffentlicht', 'ok'],
    declined: ['abgelehnt', 'warn'],
    stale: ['veraltet', 'warn'],
  };
  const [t, tone] = map[s] ?? [s, ''];
  return el('span', { class: `pill ${tone}`, 'data-testid': 'proposal-status', dataset: { status: s } }, t);
}

// ---------- Vorschlag (Vorlage) ----------

async function proposalView(id) {
  const r = await api(`/v1/proposals/${encodeURIComponent(id)}`);
  const p = r.proposal;
  const c = r.case;
  setCrumbs(
    el('a', { href: `#/wf/${encodeURIComponent(c.definition_id)}` }, c.definition_id),
    el('a', { href: `#/case/${encodeURIComponent(c.id)}` }, `Fall ${c.id.slice(0, 8)}`),
    el('span', {}, `Vorschlag ${p.revision}`),
  );

  if (p.status === 'checking') {
    const t = setTimeout(() => {
      if (location.hash === `#/proposal/${encodeURIComponent(id)}` || location.hash === `#/proposal/${id}`) route();
    }, 2000);
    cleanups.push(() => clearTimeout(t));
  }

  const actions = el('div', { class: 'row' });
  const proposer = p.proposed_by === me.name;
  if (p.status === 'ready' && decider() && !proposer) {
    actions.append(
      el(
        'button',
        {
          type: 'button',
          class: 'primary',
          'data-testid': 'publish',
          onclick: async (ev) => {
            ev.target.disabled = true;
            try {
              const out = await api(`/v1/proposals/${encodeURIComponent(id)}/publish`, { body: {}, idem: true });
              toast(`Veröffentlicht als Version ${out?.published_version ?? out?.version ?? ''}.`);
              route();
            } catch (e) {
              toast(failMessage(e), true);
              ev.target.disabled = false;
            }
          },
        },
        'Veröffentlichen',
      ),
    );
  }
  if ((p.status === 'ready' || p.status === 'blocked') && decider()) {
    const reason = el('input', { placeholder: 'Grund', 'aria-label': 'Grund der Ablehnung' });
    actions.append(
      reason,
      el(
        'button',
        {
          type: 'button',
          class: 'danger',
          'data-testid': 'decline',
          onclick: async (ev) => {
            if (!reason.value.trim()) {
              reason.focus();
              toast('Bitte einen Grund angeben.', true);
              return;
            }
            ev.target.disabled = true;
            try {
              await api(`/v1/proposals/${encodeURIComponent(id)}/decline`, { body: { reason: reason.value.trim() }, idem: true });
              toast('Vorschlag abgelehnt.');
              route();
            } catch (e) {
              toast(failMessage(e), true);
              ev.target.disabled = false;
            }
          },
        },
        'Ablehnen',
      ),
    );
  }

  const blockers = r.blockers ?? [];
  const regressions = r.regressions ?? [];
  const fields = r.fields ?? [];
  const criteria = r.criteria ?? [];
  const stories = r.stories ?? [];
  const mutants = Array.isArray(r.mutants) ? r.mutants : [];
  const cov = r.coverage;
  const timeline = r.timeline ?? [];
  const changed = [
    ...fields.map((f) => ({ what: f.field, was: f.was, now: f.now })),
    ...(r.changes?.edited ?? []).map((e) => ({ what: `${e.id} · ${e.field}`, was: e.was, now: e.now })),
  ];
  const added = r.changes?.added ?? [];
  const removed = r.changes?.removed ?? [];
  const relabeled = r.changes?.relabeled ?? [];
  // Was ein Publisher vor dem Knopf sehen muss: mehr Rechte, eine andere
  // Richtlinie, Szenarien, die nicht mehr urteilen, laufende Instanzen.
  const risks = [
    ...(r.widened ?? []).map((w) => el('li', { class: 'notice bad small' }, `Erweitert: ${w}`)),
    r.policy_changed ? el('li', { class: 'notice bad small' }, 'Die Richtlinie (Policy) des Workflows ändert sich.') : null,
    ...(r.withdrawn ?? []).map((w) => el('li', { class: 'notice small' }, `Zurückgezogenes Szenario: ${w.name} (von ${w.by})`)),
    r.edits_not_in_draft ? el('li', { class: 'notice small' }, 'Die Änderungen im Diagramm stecken nicht in diesem Entwurf: er wurde von Hand geschrieben.') : null,
    r.live_instances ? el('li', { class: 'notice small' }, `${r.live_instances} Instanz(en) laufen noch auf der veröffentlichten Version.`) : null,
    ...(r.probes ?? []).map((pr) => el('li', { class: `notice small ${pr.verdict === 'passed' ? 'ok' : 'bad'}` }, `Probe ${pr.agent}@${pr.version}: ${pr.passed}/${pr.runs} (nötig ${pr.required}), ${pr.verdict}`)),
  ].filter(Boolean);

  const side = el(
      'aside',
      { class: 'side' },
      el(
        'section',
        { class: 'card' },
        intentBlock(c.intent, `Vorschlag ${p.revision}`),
        el('p', { class: 'row small' }, proposalPill(p.status), el('span', { class: 'muted' }, `Revision ${p.revision} · vorgeschlagen von ${p.proposed_by} · Basis v${p.base_version}`), p.published_version ? pill(`v${p.published_version}`, 'ok') : null),
        p.status === 'checking' ? el('p', { class: 'notice' }, 'Die Engine spielt die Szenarien durch und prüft Abdeckung und Mutanten. Die Seite aktualisiert sich.') : null,
        actions,
        p.status === 'ready' && !decider() ? el('p', { class: 'muted small' }, 'Veröffentlichen kann nur eine Person mit der Rolle publisher (ohne author), die nicht vorgeschlagen hat.') : null,
      ),
      risks.length
        ? el('section', { class: 'card', 'data-testid': 'risks' }, el('h2', {}, 'Vor dem Veröffentlichen lesen'), el('ul', { class: 'plain' }, risks))
        : null,
      blockers.length
        ? el('section', { class: 'card', 'data-testid': 'blockers' }, el('h2', {}, 'Was blockiert'), el('ul', { class: 'plain' }, blockers.map((b) => el('li', { class: 'notice bad small' }, typeof b === 'string' ? b : b.message ?? b.text ?? JSON.stringify(b)))))
        : null,
      changed.length || added.length || removed.length || relabeled.length
        ? el(
            'section',
            { class: 'card', 'data-testid': 'fields' },
            el('h2', {}, 'Was sich ändert'),
            changed.length
              ? el('table', {}, el('thead', {}, el('tr', {}, el('th', {}, 'Wo'), el('th', {}, 'Vorher'), el('th', {}, 'Nachher'))), el('tbody', {}, changed.map((f) => el('tr', {}, el('td', {}, f.what), el('td', {}, str(f.was)), el('td', {}, str(f.now))))))
              : null,
            added.length ? el('p', { class: 'small' }, 'Neu: ', added.map((n) => n.label ?? n.id).join(', ')) : null,
            removed.length ? el('p', { class: 'small' }, 'Entfällt: ', removed.map((n) => n.label ?? n.id).join(', ')) : null,
            relabeled.length ? el('p', { class: 'small' }, 'Umbenannt: ', relabeled.map((n) => `${n.was} → ${n.now}`).join(', ')) : null,
          )
        : null,
      el(
        'section',
        { class: 'card', 'data-testid': 'review-criteria' },
        el('h2', {}, 'Kriterien'),
        el(
          'table',
          {},
          el('thead', {}, el('tr', {}, el('th', {}, ''), el('th', {}, 'Kriterium'), el('th', {}, 'Bestätigt'), el('th', {}, 'Abgedeckt'))),
          el(
            'tbody',
            {},
            criteria.map((k) =>
              el('tr', {}, el('td', {}, k.id), el('td', {}, k.text, k.scenarios?.length ? el('div', { class: 'muted small' }, k.scenarios.join(', ')) : null), el('td', {}, k.confirmed ? pill('ja', 'ok') : pill('nein', 'warn')), el('td', {}, k.covered ? pill('ja', 'ok') : pill('nein', 'bad'))),
            ),
          ),
        ),
      ),
      el(
        'section',
        { class: 'card', 'data-testid': 'stories' },
        el('h2', {}, 'Szenarien'),
        stories.length
          ? el(
              'ul',
              { class: 'plain' },
              stories.map((s) =>
                el(
                  'li',
                  {},
                  el('div', { class: 'change' }, el('strong', {}, s.name), s.passed ? pill('bestanden', 'ok') : pill('nicht bestanden', 'bad')),
                  el('div', { class: 'muted small' }, `von ${s.by}`, s.criteria?.length ? ` · ${s.criteria.join(', ')}` : ''),
                  s.story ? el('details', {}, el('summary', {}, 'Ablauf'), el('pre', {}, s.story)) : null,
                  s.detail ? el('p', { class: 'notice bad small' }, s.detail) : null,
                ),
              ),
            )
          : el('p', { class: 'muted' }, p.status === 'checking' ? 'Läuft …' : 'Keine Szenarien.'),
      ),
      regressions.length
        ? el(
            'section',
            { class: 'card', 'data-testid': 'regressions' },
            el('h2', {}, 'Rückschritte gegenüber der veröffentlichten Version'),
            el('ul', { class: 'plain' }, regressions.map((g) => el('li', {}, el('strong', {}, g.scenario), g.detail ? el('p', { class: 'notice bad small' }, g.detail) : null, g.story ? el('details', {}, el('summary', {}, 'Ablauf'), el('pre', {}, g.story)) : null))),
          )
        : null,
      mutants.length
        ? el(
            'section',
            { class: 'card', 'data-testid': 'mutants' },
            el('h2', {}, `Gegenproben (${mutants.filter((m) => m.outcome === 'killed').length} von ${mutants.length} erkannt)`),
            el('p', { class: 'muted small' }, 'Die Engine verändert den Entwurf absichtlich. Ein Szenario muss jede Veränderung bemerken, sonst prüfen die Szenarien diese Stelle nicht.'),
            el(
              'ul',
              { class: 'plain small' },
              mutants.map((m) => el('li', { class: 'change' }, el('span', {}, m.label ?? m.id), m.outcome === 'killed' ? pill(`erkannt: ${m.killed_by ?? ''}`, 'ok') : pill(m.outcome ?? '?', 'bad'))),
            ),
          )
        : null,
      r.diff ? el('section', { class: 'card' }, el('h2', {}, 'Code-Diff'), el('pre', { 'data-testid': 'diff' }, typeof r.diff === 'string' ? r.diff : JSON.stringify(r.diff, null, 2))) : null,
      r.edits?.length
        ? el('section', { class: 'card' }, el('h2', {}, 'Verlauf der Änderungen'), el('ul', {}, r.edits.map((e) => el('li', {}, e.text, el('span', { class: 'muted small' }, ` · ${e.by}, ${e.via}, ${fmtTime(e.at)}`)))))
        : null,
      timeline.length
        ? el('section', { class: 'card' }, el('h2', {}, 'Zeitleiste'), el('ul', { class: 'plain small' }, timeline.map((t) => el('li', {}, el('span', { class: 'muted' }, fmtTime(t.at)), ' ', t.by ? `${t.by}: ` : '', t.text))))
        : null,
    );
  let env = null;
  if (c.origin === 'diagram') {
    try {
      env = await api(`/v1/authoring/cases/${encodeURIComponent(c.id)}/diagram?format=blueprint`);
    } catch {
      // Ohne Entwurf bleibt es bei der Liste.
    }
  }
  // Der Entwurf des Falls kann nach weiteren Änderungen ein anderer sein als
  // der vorgeschlagene; dann zeigt das Diagramm nicht, was veröffentlicht würde.
  if (env && env.meta.code_hash !== p.code_hash) {
    side.append(el('p', { class: 'notice small' }, 'Der Entwurf des Falls hat sich seit diesem Vorschlag geändert; das Diagramm wird deshalb nicht gezeigt.'));
    env = null;
  }
  if (!env) {
    main.replaceChildren(el('div', { class: 'side' }, side));
    document.body.dataset.ready = '1';
    return;
  }
  const canvas = el('div', { class: 'canvas', id: 'canvas' });
  main.replaceChildren(el('div', { class: 'split' }, canvas, side));
  const flow = await mountBlueprint(canvas, env, { focus: (r.changes?.edited ?? []).map((e) => e.id).concat(added.map((n) => n.id)) });
  // Abdeckung der Szenarien auf dem Entwurf: grün, was ein Szenario durchläuft, grau, was keins erreicht.
  if (cov?.nodes && (!cov.code_hash || cov.code_hash === env.meta.code_hash)) flow.setStatuses(cov.nodes, cov.edges ?? {});
  document.body.dataset.ready = '1';
}

function str(v) {
  return v === undefined || v === null ? '—' : typeof v === 'string' ? v : JSON.stringify(v);
}

// ---------- Instanz live ----------

async function instanceView(id) {
  setCrumbs(el('span', {}, `Instanz ${id.slice(0, 8)}`));
  const ag = await api(`/v1/agents/${encodeURIComponent(id)}`);
  setCrumbs(el('a', { href: `#/wf/${encodeURIComponent(ag.definition)}` }, ag.definition), el('span', {}, `Instanz ${id.slice(0, 8)}`));
  const env = await api(`/v1/workflows/${encodeURIComponent(ag.definition)}/diagram?format=blueprint&version=${ag.definition_version}`);
  const canvas = el('div', { class: 'canvas', id: 'canvas' });
  const state = el('span', { 'data-testid': 'run-status' }, pill(ag.status));
  const log = el('ul', { class: 'plain small', 'data-testid': 'run-log' });
  main.replaceChildren(
    el(
      'div',
      { class: 'split' },
      canvas,
      el(
        'aside',
        { class: 'side' },
        el('section', { class: 'card' }, el('h1', {}, ag.definition), el('p', { class: 'row small' }, state, el('span', { class: 'muted' }, `v${ag.definition_version} · ${id}`)), ag.failure ? el('p', { class: 'notice bad' }, ag.failure) : null),
        el('section', { class: 'card' }, el('h2', {}, 'Ereignisse'), log),
      ),
    ),
  );
  const flow = await mountBlueprint(canvas, env, {});
  const st = await api(`/v1/workflows/instances/${encodeURIComponent(id)}/flowit-state`);
  if (st.code_hash && st.code_hash !== env.meta.code_hash) {
    toast('Diagramm und Instanz passen nicht zusammen (code_hash).', true);
  }
  flow.setStatuses(st.nodes ?? {}, st.edges ?? {});
  document.body.dataset.ready = '1';

  const ctl = new AbortController();
  cleanups.push(() => ctl.abort());
  let starts = 0;
  streamRun(id, ctl.signal, (m) => {
    // Ein zweiter Start ist ein neuer Lauf, nach einer Migration auf einem
    // anderen Diagramm: neu laden statt Status auf fremde Knoten legen.
    if (m.type === 'run.start' && ++starts > 1) {
      route();
      return;
    }
    if (m.type === 'node.status') flow.setNodeStatus(m.id, m.status, m.message ? { message: m.message } : undefined);
    else if (m.type === 'edge.status') flow.setEdgeStatus(m.id, m.status ?? null);
    else if (m.type === 'run.end' || m.type === 'run.error') {
      state.replaceChildren(pill(m.status ?? (m.type === 'run.error' ? 'failed' : 'completed'), m.type === 'run.error' ? 'bad' : 'ok'));
    } else if (m.type === 'run.start') state.replaceChildren(pill('running', 'info'));
    log.prepend(el('li', {}, `${new Date().toLocaleTimeString('de-DE')} ${m.type}${m.id ? ` ${m.id}` : ''}${m.status ? ` → ${m.status}` : ''}${m.message ? `: ${m.message}` : ''}`));
    while (log.children.length > 200) log.lastChild.remove();
  }).catch((e) => {
    if (!ctl.signal.aborted) toast(`Live-Stream beendet: ${failMessage(e)}`, true);
  });
}

/** Liest einen SSE-Stream per fetch, weil EventSource keinen Header senden kann. */
async function streamRun(id, signal, onMessage) {
  const res = await fetch(`/v1/workflows/instances/${encodeURIComponent(id)}/flowit`, {
    headers: { Authorization: `Bearer ${token()}`, Accept: 'text/event-stream' },
    signal,
  });
  if (!res.ok || !res.body) throw new ApiError(res.status, { error: await res.text() });
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let buf = '';
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    buf += value;
    let i = buf.indexOf('\n\n');
    while (i >= 0) {
      const frame = buf.slice(0, i);
      buf = buf.slice(i + 2);
      const data = frame
        .split('\n')
        .filter((l) => l.startsWith('data:'))
        .map((l) => l.slice(5).replace(/^ /, ''))
        .join('\n');
      if (data) {
        try {
          onMessage(JSON.parse(data));
        } catch {
          // Ein kaputter Frame stoppt den Stream nicht.
        }
      }
      i = buf.indexOf('\n\n');
    }
  }
}

// ---------- Router ----------

async function route() {
  for (const f of cleanups.splice(0)) {
    try {
      f();
    } catch {
      // weiter aufräumen
    }
  }
  delete document.body.dataset.ready;
  if (!token()) {
    loginView();
    return;
  }
  if (!me) {
    try {
      me = await api('/v1/me', { noLogout: true });
      renderWho();
    } catch {
      sessionStorage.removeItem(TOKEN_KEY);
      loginView('Bitte erneut anmelden.');
      return;
    }
  }
  try {
    const [kind, id, extra] = location.hash.replace(/^#\/?/, '').split('/').map(decodeURIComponent);
    if (kind === 'wf' && id) await workflowView(id, extra);
    else if (kind === 'case' && id) await caseView(id);
    else if (kind === 'proposal' && id) await proposalView(id);
    else if (kind === 'instance' && id) await instanceView(id);
    else await homeView();
  } catch (e) {
    if (e instanceof ApiError && e.status === 401) return;
    main.replaceChildren(el('section', { class: 'card' }, el('h1', {}, 'Fehler'), el('p', { class: 'notice bad', role: 'alert' }, failMessage(e)), el('a', { href: '#/' }, 'Zur Übersicht')));
  }
}

window.addEventListener('hashchange', route);
if (matchMedia('(prefers-color-scheme: dark)').matches) document.documentElement.dataset.bsTheme = 'dark';
route();

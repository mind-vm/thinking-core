package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// Where a diagram edit came from, for the review: an edit made through an MCP
// client reads as a person's, so the record says which door it came through.
const (
	ViaAPI = "api"
	ViaMCP = "mcp"
	ViaCLI = "cli"
)

// maxDiagramEdits is the most one request may change; Apply holds the same
// bound, stated here so the request is refused before a transaction opens.
const maxDiagramEdits = 10

// ErrInterfaceChanged is an edit to a confirmed case that would change the
// interface a person confirmed: a new approver role is a new name in what the
// scenario writer sees, and the confirmation covers the old list.
var ErrInterfaceChanged = fmt.Errorf("%w: interface_changed", ErrState)

// DiagramEditSpec is one request to change a workflow in its diagram.
type DiagramEditSpec struct {
	DefinitionID string
	// BaseVersion and CodeHash say what the caller was looking at. A caller
	// that edited a diagram which is no longer the latest would otherwise
	// overwrite what a newer version says.
	BaseVersion int
	CodeHash    string
	// CaseID is a follow-up edit to the case an earlier edit opened. Empty
	// starts a new case. For a follow-up, CodeHash is the hash of the draft
	// the case holds, not of the base.
	CaseID         string
	Edits          []diagram.Edit
	Via            string
	IdempotencyKey string
}

// DiagramEdit is one recorded edit of a diagram case.
type DiagramEdit struct {
	ID           string            `json:"id"`
	CaseID       string            `json:"case_id"`
	Seq          int               `json:"seq"`
	By           string            `json:"by"`
	Via          string            `json:"via"`
	BaseCodeHash string            `json:"base_code_hash"`
	CodeHash     string            `json:"code_hash"`
	Steps        []diagram.Step    `json:"steps"`
	Renamed      map[string]string `json:"renamed"`
	Warnings     []string          `json:"warnings"`
	// Definition is the whole draft the edit produced, in the form a proposal
	// takes.
	Definition json.RawMessage `json:"definition"`
	CreatedAt  time.Time       `json:"created_at"`
}

// DiagramEditResult is the answer to an edit: the case it landed in, the
// recorded edit and what the draft's diagram does to the base's. The changes
// are a static preview; the engine's own proposal check is what judges.
type DiagramEditResult struct {
	Case    Case            `json:"case"`
	Edit    DiagramEdit     `json:"edit"`
	Changes diagram.Changes `json:"changes"`
	// Diagram is the draft's own diagram, with the edits it offers next. It is
	// built in the request's transaction, so it is the draft that was stored.
	Diagram diagram.Envelope `json:"diagram"`
	// Proposal is set when the edit landed in a case that was ready to be
	// proposed (confirmed, with scenarios another author wrote), so the draft
	// is already being checked.
	Proposal *Proposal `json:"proposal,omitempty"`
	// Next says which step the case is waiting for and who takes it. An edit
	// is never judged in its own request: the engine's check runs on the
	// proposal.
	Next string `json:"next"`
}

// appliedDoc is diagram_edits.applied. A stored shape of its own, so the
// engine's struct can change without changing what a record means.
type appliedDoc struct {
	Steps    []diagram.Step    `json:"steps"`
	Renamed  map[string]string `json:"renamed"`
	Warnings []string          `json:"warnings"`
}

// requestDoc is diagram_edits.request: what the caller asked for.
type requestDoc struct {
	Definition  string         `json:"definition"`
	BaseVersion int            `json:"base_version"`
	CodeHash    string         `json:"code_hash"`
	CaseID      string         `json:"case_id,omitempty"`
	Edits       []diagram.Edit `json:"edits"`
}

const diagramEditCols = `id::text, case_id::text, seq, by_name, via, base_code_hash, code_hash, applied::text, definition::text, created_at`

func scanDiagramEdit(row pgx.Row) (DiagramEdit, error) {
	var d DiagramEdit
	var applied, def string
	err := row.Scan(&d.ID, &d.CaseID, &d.Seq, &d.By, &d.Via, &d.BaseCodeHash, &d.CodeHash, &applied, &def, &d.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return DiagramEdit{}, ErrNotFound
	}
	if err != nil {
		return DiagramEdit{}, fmt.Errorf("workflow: read diagram edit: %w", err)
	}
	d.CreatedAt = d.CreatedAt.UTC() // same zone as every other time in a case view
	var a appliedDoc
	if err := json.Unmarshal([]byte(applied), &a); err != nil {
		return DiagramEdit{}, fmt.Errorf("workflow: diagram edit %s is unreadable: %w", d.ID, err)
	}
	d.Steps, d.Renamed, d.Warnings = a.Steps, a.Renamed, a.Warnings
	if d.Steps == nil {
		d.Steps = []diagram.Step{}
	}
	if d.Renamed == nil {
		d.Renamed = map[string]string{}
	}
	if d.Warnings == nil {
		d.Warnings = []string{}
	}
	d.Definition = json.RawMessage(def)
	return d, nil
}

// EditDiagram applies typed edits to the latest version of a workflow and
// lands the result in a case of its own, never in a version: a diagram edit
// changes who approves, above what and by when, so it is judged and published
// by the same people and the same rules as any other change (ADR-0034).
//
// The caller needs the author role (or is the admin) and is a person: an
// in-process assistant has the author pack for changes the model writes, and
// an edit it could make here would not be one a person asked for.
func (e *Engine) EditDiagram(ctx context.Context, tenantID string, actor Actor, spec DiagramEditSpec) (DiagramEditResult, error) {
	if strings.HasPrefix(actor.Name, agentActorPrefix) {
		return DiagramEditResult{}, fmt.Errorf("%w: %s is an assistant; a diagram edit is a person's", ErrForbidden, actor.Name)
	}
	if err := authorOrAdmin(actor, "editing a diagram"); err != nil {
		return DiagramEditResult{}, err
	}
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return DiagramEditResult{}, err
	}
	switch {
	case spec.CaseID == "" && spec.DefinitionID == "":
		return DiagramEditResult{}, invalidf("name the workflow to edit")
	case len(spec.DefinitionID) > 200:
		return DiagramEditResult{}, invalidf("the workflow id is %d bytes, over the 200 allowed", len(spec.DefinitionID))
	case spec.CaseID == "" && spec.BaseVersion <= 0:
		return DiagramEditResult{}, invalidf("name the base version you loaded (the version of the diagram you edited)")
	case spec.CodeHash == "":
		return DiagramEditResult{}, invalidf("name the code hash of the diagram you edited (meta.code_hash), so an edit is never made to code you did not see")
	case len(spec.Edits) == 0:
		return DiagramEditResult{}, invalidf("no edits")
	case len(spec.Edits) > maxDiagramEdits:
		return DiagramEditResult{}, invalidf("%d edits, over the %d one request may make; send the rest as a follow-up", len(spec.Edits), maxDiagramEdits)
	case !slices.Contains([]string{ViaAPI, ViaMCP, ViaCLI}, spec.Via):
		return DiagramEditResult{}, invalidf("via must be %q, %q or %q", ViaAPI, ViaMCP, ViaCLI)
	case len(spec.IdempotencyKey) > maxIdempotencyKey:
		return DiagramEditResult{}, invalidf("the idempotency key is %d bytes, over the %d it may have", len(spec.IdempotencyKey), maxIdempotencyKey)
	}
	kind, hash := idemPrint("diagram_edit", []any{spec.DefinitionID, spec.BaseVersion, spec.CodeHash, spec.CaseID, spec.Edits, spec.Via})
	var out DiagramEditResult
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		if spec.IdempotencyKey != "" {
			// Before the state checks: a retry of an edit that went through
			// must get it back even if the base has moved on since.
			prev, err := e.diagramEditByKey(ctx, tx, tenantID, spec.IdempotencyKey, kind, hash)
			if err == nil {
				out, err = e.diagramEditResult(ctx, tx, tenantID, prev)
				return err
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		var err error
		out, err = e.editDiagramTx(ctx, tx, tenantID, actor, spec, kind, hash)
		return err
	})
	var pgErr *pgconn.PgError
	if spec.IdempotencyKey != "" && errors.As(err, &pgErr) && pgErr.Code == "23505" {
		// A concurrent request with the same key committed between the look
		// and the insert; the retry's answer is that edit.
		prev, rerr := e.diagramEditByKey(ctx, e.pool, tenantID, spec.IdempotencyKey, kind, hash)
		if errors.Is(rerr, ErrIdempotencyReuse) {
			return DiagramEditResult{}, rerr
		}
		if rerr != nil {
			return DiagramEditResult{}, err
		}
		return e.diagramEditResult(ctx, e.pool, tenantID, prev)
	}
	return out, err
}

// LatestDiagramEdit is the newest edit of a diagram case: what a caller who
// has just read it proposes by name. An author or a publisher may read it, as
// both read the case. An unknown case (or another tenant's) is not found; a
// case that is not a diagram case, or a diagram case without an edit, says so.
func (e *Engine) LatestDiagramEdit(ctx context.Context, tenantID string, actor Actor, caseID string) (DiagramEdit, error) {
	if err := requireRole(actor, "reading a diagram edit", AuthorRole, PublisherRole); err != nil {
		return DiagramEdit{}, err
	}
	if err := notFoundIfNotUUID(tenantID, caseID); err != nil {
		return DiagramEdit{}, err
	}
	c, err := scanCase(e.pool.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1 AND tenant_id = $2`, caseID, tenantID))
	if err != nil {
		return DiagramEdit{}, err
	}
	if c.Origin != OriginDiagram {
		return DiagramEdit{}, fmt.Errorf("%w: case %s is not a diagram case; propose a draft of your own", ErrState, c.ID)
	}
	d, err := scanDiagramEdit(e.pool.QueryRow(ctx, `SELECT `+diagramEditCols+` FROM diagram_edits WHERE tenant_id = $1 AND case_id = $2 ORDER BY seq DESC LIMIT 1`, tenantID, caseID))
	if errors.Is(err, ErrNotFound) {
		return DiagramEdit{}, fmt.Errorf("%w: case %s has no diagram edit; name the code hash, or edit first", ErrNotFound, caseID)
	}
	return d, err
}

// diagramEditByKey is the edit a key made, ErrIdempotencyReuse when the key
// named another request, ErrNotFound when none holds it.
func (e *Engine) diagramEditByKey(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tenantID, key, kind, hash string) (DiagramEdit, error) {
	d, err := scanDiagramEdit(q.QueryRow(ctx, `SELECT `+diagramEditCols+` FROM diagram_edits WHERE tenant_id = $1 AND idem_key = $2`, tenantID, key))
	if err != nil {
		return DiagramEdit{}, err
	}
	var oldKind, oldHash *string
	if err := q.QueryRow(ctx, `SELECT idem_kind, idem_hash FROM diagram_edits WHERE id = $1`, d.ID).Scan(&oldKind, &oldHash); err != nil {
		return DiagramEdit{}, fmt.Errorf("workflow: read diagram edit key: %w", err)
	}
	if !sameRequest(oldKind, oldHash, kind, hash) {
		return DiagramEdit{}, ErrIdempotencyReuse
	}
	return d, nil
}

// diagramEditResult is the answer for an edit already recorded: the case as it
// is now and the preview against the case's base.
func (e *Engine) diagramEditResult(ctx context.Context, q pgstore.Querier, tenantID string, d DiagramEdit) (DiagramEditResult, error) {
	c, err := scanCase(q.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1 AND tenant_id = $2`, d.CaseID, tenantID))
	if err != nil {
		return DiagramEditResult{}, err
	}
	draft, err := ParseDraft(d.Definition)
	if err != nil {
		return DiagramEditResult{}, fmt.Errorf("workflow: diagram edit %s is unreadable: %w", d.ID, err)
	}
	ch, err := e.diagramPreview(ctx, q, tenantID, c.DefinitionID, c.BaseVersion, draft)
	if err != nil {
		return DiagramEditResult{}, err
	}
	env, err := e.draftDiagram(ctx, q, tenantID, d.Definition, c.BaseVersion)
	if err != nil {
		return DiagramEditResult{}, err
	}
	var prop *Proposal
	if p, err := scanProposal(q.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE diagram_edit = $1 ORDER BY revision DESC LIMIT 1`, d.ID)); err == nil {
		prop = &p.Proposal
	} else if !errors.Is(err, ErrNotFound) {
		return DiagramEditResult{}, err
	}
	return DiagramEditResult{Case: c, Edit: d, Changes: ch, Diagram: env, Proposal: prop, Next: nextAfterEdit(c, d.By, prop, "")}, nil
}

func (e *Engine) editDiagramTx(ctx context.Context, tx pgx.Tx, tenantID string, actor Actor, spec DiagramEditSpec, kind, hash string) (DiagramEditResult, error) {
	var (
		c       Case
		isNew   = spec.CaseID == ""
		defID   = spec.DefinitionID
		baseVer = spec.BaseVersion
		work    Definition // what the edits apply to
	)
	if !isNew {
		var err error
		if c, err = lockCase(ctx, tx, tenantID, spec.CaseID); err != nil {
			return DiagramEditResult{}, err
		}
		switch {
		case c.Status == CaseClosed:
			return DiagramEditResult{}, fmt.Errorf("%w: case %s is closed", ErrState, c.ID)
		case c.Origin != OriginDiagram:
			return DiagramEditResult{}, fmt.Errorf("%w: case %s is not a diagram case; only an edit made in the diagram takes a follow-up", ErrState, c.ID)
		case defID != "" && defID != c.DefinitionID:
			return DiagramEditResult{}, invalidf("case %s is for %s, not %s", c.ID, c.DefinitionID, defID)
		}
		defID = c.DefinitionID
		if baseVer != 0 && baseVer != c.BaseVersion {
			return DiagramEditResult{}, invalidf("case %s was opened on version %d of %s, not %d", c.ID, c.BaseVersion, defID, baseVer)
		}
		baseVer = c.BaseVersion
	}
	latest, err := latestVersion(ctx, tx, tenantID, defID)
	if err != nil {
		return DiagramEditResult{}, err
	}
	switch {
	case latest == 0:
		return DiagramEditResult{}, fmt.Errorf("%w: definition %q", ErrNotFound, defID)
	case baseVer > latest:
		return DiagramEditResult{}, fmt.Errorf("%w: definition %q has no version %d (the latest is %d)", ErrNotFound, defID, baseVer, latest)
	case baseVer < latest:
		return DiagramEditResult{}, fmt.Errorf("%w: version %d of %s was published since you loaded version %d; reload the diagram and edit again", ErrState, latest, defID, baseVer)
	}
	base, err := loadDefinition(ctx, tx, tenantID, defID, baseVer)
	if err != nil {
		return DiagramEditResult{}, err
	}
	if base.Kind != KindWorkflow {
		return DiagramEditResult{}, invalidf("definition %s is an agent, not a workflow", defID)
	}

	// The draft is the base with another script and the base's own agent pins.
	// Resolving the agents again would take the latest version of each, so an
	// edit of a threshold would silently upgrade klassifizieren@1 to @2 and
	// the check would judge an agent nobody chose.
	work = base
	if isNew {
		if spec.CodeHash != base.CodeHash {
			return DiagramEditResult{}, fmt.Errorf("%w: the code of version %d of %s is not the code you edited; reload the diagram of the latest version and try again", ErrState, baseVer, defID)
		}
	} else {
		last, err := scanDiagramEdit(tx.QueryRow(ctx, `SELECT `+diagramEditCols+` FROM diagram_edits WHERE case_id = $1 ORDER BY seq DESC LIMIT 1`, c.ID))
		if err != nil {
			return DiagramEditResult{}, fmt.Errorf("workflow: case %s has no edit to follow up: %w", c.ID, err)
		}
		if spec.CodeHash != last.CodeHash {
			return DiagramEditResult{}, fmt.Errorf("%w: case %s holds a newer draft than the one you read; read it with case_diagram (or GET /v1/authoring/cases/%s/diagram) and try again", ErrState, c.ID, c.ID)
		}
		prev, err := ParseDraft(last.Definition)
		if err != nil {
			return DiagramEditResult{}, fmt.Errorf("workflow: diagram edit %s is unreadable: %w", last.ID, err)
		}
		work = prev
		work.Version, work.CodeHash = baseVer, last.CodeHash
		work.Agents = base.Agents
	}

	if err := editable(work); err != nil {
		return DiagramEditResult{}, err
	}
	agentDefs, err := simAgentDefs(ctx, tx, tenantID, work)
	if err != nil {
		return DiagramEditResult{}, err
	}
	roles, err := tenantRoles(ctx, tx, tenantID)
	if err != nil {
		return DiagramEditResult{}, err
	}
	applied, err := diagram.Apply(work.Code, DiagramOptions(e.opts, work, agentDefs), spec.Edits,
		diagram.EditLimits{Roles: roles, MaxTTL: maxApproveTTL, MaxWait: maxWaitTimeout})
	if err != nil {
		// An *EditError is the caller's to read (which edit, what to do next),
		// so it is returned as it is.
		return DiagramEditResult{}, err
	}
	draft := work
	draft.Code, draft.CodeHash = applied.Code, CodeHash(applied.Code)

	if isNew {
		if c, err = e.openDiagramCase(ctx, tx, tenantID, actor, base, applied.Steps, spec.Edits); err != nil {
			return DiagramEditResult{}, err
		}
	} else {
		merged, added := mergeRoles(c.Interface, spec.Edits)
		if len(added) > 0 {
			if c.Status == CaseConfirmed {
				return DiagramEditResult{}, fmt.Errorf("%w: case %s is confirmed and this edit adds the approver role %s, which its interface does not name; close the case and start a new edit from the diagram", ErrInterfaceChanged, c.ID, strings.Join(added, ", "))
			}
			if merged, err = normalizeInterface(merged); err != nil {
				return DiagramEditResult{}, err
			}
			c.Interface = merged
			c.CriteriaHash = caseHash(c)
			ifaceJSON, _ := json.Marshal(c.Interface)
			if _, err := tx.Exec(ctx, `UPDATE authoring_cases SET interface = $2::json, criteria_hash = $3 WHERE id = $1`, c.ID, string(ifaceJSON), c.CriteriaHash); err != nil {
				return DiagramEditResult{}, fmt.Errorf("workflow: store interface: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE authoring_cases SET updated_at = now() WHERE id = $1`, c.ID); err != nil {
			return DiagramEditResult{}, err
		}
	}

	defJSON, err := inlineDraft(draft)
	if err != nil {
		return DiagramEditResult{}, err
	}
	reqJSON, _ := json.Marshal(requestDoc{Definition: defID, BaseVersion: baseVer, CodeHash: spec.CodeHash, CaseID: spec.CaseID, Edits: spec.Edits})
	appJSON, _ := json.Marshal(appliedDoc{Steps: applied.Steps, Renamed: applied.Renamed, Warnings: applied.Warnings})
	var key, kindArg, hashArg *string
	if spec.IdempotencyKey != "" {
		key, kindArg, hashArg = &spec.IdempotencyKey, &kind, &hash
	}
	var id string
	err = tx.QueryRow(ctx,
		`INSERT INTO diagram_edits (tenant_id, case_id, seq, by_name, via, base_code_hash, code_hash, request, applied, definition, idem_key, idem_kind, idem_hash)
		 SELECT $1, $2, coalesce(max(seq), 0) + 1, $3, $4, $5, $6, $7::json, $8::json, $9::json, $10, $11, $12
		 FROM diagram_edits WHERE case_id = $2
		 RETURNING id::text`,
		tenantID, c.ID, actor.Name, spec.Via, work.CodeHash, draft.CodeHash, string(reqJSON), string(appJSON), string(defJSON), key, kindArg, hashArg).Scan(&id)
	if err != nil {
		return DiagramEditResult{}, fmt.Errorf("workflow: store diagram edit: %w", err)
	}
	rec, err := scanDiagramEdit(tx.QueryRow(ctx, `SELECT `+diagramEditCols+` FROM diagram_edits WHERE id = $1`, id))
	if err != nil {
		return DiagramEditResult{}, err
	}
	if c, err = scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, c.ID)); err != nil {
		return DiagramEditResult{}, err
	}
	// A confirmed case with scenarios another author wrote needs nothing more
	// before it is checked, so the edit goes straight to the check: waiting for
	// a second request would leave a ready draft that nobody was told of.
	if !isNew {
		// An earlier draft of this case lacks the edit just made; published
		// later, it would drop it.
		if _, err := tx.Exec(ctx,
			`UPDATE proposals SET status = 'stale', failure = $2
			 WHERE case_id = $1 AND diagram_edit IS NOT NULL AND status IN ('checking', 'ready', 'blocked')`,
			c.ID, supersededMsg); err != nil {
			return DiagramEditResult{}, fmt.Errorf("workflow: supersede proposals: %w", err)
		}
	}
	var prop *Proposal
	refusal := ""
	if readyToPropose(c, actor.Name) {
		parsed, err := ParseDraft(defJSON)
		if err != nil {
			return DiagramEditResult{}, err
		}
		// In a savepoint: a draft the proposal rules refuse (a pack the host
		// did not list) must not throw away an edit that was valid.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return DiagramEditResult{}, err
		}
		pid, err := e.proposeTx(ctx, sp, tenantID, actor, c, parsed, &rec.ID, "", "", "")
		switch {
		case err == nil:
			if err = sp.Commit(ctx); err != nil {
				return DiagramEditResult{}, err
			}
			p, err := scanProposal(tx.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE id = $1`, pid))
			if err != nil {
				return DiagramEditResult{}, err
			}
			prop = &p.Proposal
		case errors.Is(err, ErrInvalid) || errors.Is(err, ErrInvalidDefinition):
			_ = sp.Rollback(ctx)
			refusal = err.Error()
		default:
			_ = sp.Rollback(ctx)
			return DiagramEditResult{}, err
		}
	}
	ch, err := e.diagramPreview(ctx, tx, tenantID, defID, baseVer, draft)
	if err != nil {
		return DiagramEditResult{}, err
	}
	env, err := e.draftDiagram(ctx, tx, tenantID, rec.Definition, c.BaseVersion)
	if err != nil {
		return DiagramEditResult{}, err
	}
	return DiagramEditResult{Case: c, Edit: rec, Changes: ch, Diagram: env, Proposal: prop, Next: nextAfterEdit(c, actor.Name, prop, refusal)}, nil
}

const supersededMsg = "a newer diagram edit on this case replaced this draft"

// readyToPropose is what proposeTx would accept for this proposer, asked
// beforehand so an edit that cannot be proposed yet is still recorded.
func readyToPropose(c Case, proposer string) bool {
	return c.Status == CaseConfirmed && len(c.Scenarios) > 0 &&
		!slices.ContainsFunc(c.Scenarios, func(s CaseScenario) bool { return s.By == proposer })
}

// nextAfterEdit names the step a diagram case waits for and who takes it, in
// the order the loop has them: confirmation by another person, scenarios from
// another author, a proposal, the check, a publisher.
func nextAfterEdit(c Case, editor string, prop *Proposal, refusal string) string {
	switch {
	case refusal != "":
		return fmt.Sprintf("the edit is stored, but its draft was refused as a proposal: %s; fix that and propose the edit again", refusal)
	case prop != nil:
		return fmt.Sprintf("proposal %s is being checked; when it is ready, a publisher who did not edit or propose it reads the review and publishes it", prop.ID)
	case c.Status == CaseCriteria && len(c.Criteria) == 0:
		// Scenarios are refused until the criteria are confirmed, so the order
		// is criteria, confirmation, scenarios, proposal; the next text must
		// not offer a step the engine would turn away.
		why := ""
		if c.CarriedFrom == "" {
			why = ", because the base version was published without a case"
		}
		return fmt.Sprintf("case %s carries no criteria%s; an author writes them first (revise_criteria, or PUT /v1/authoring/cases/%s/criteria), a publisher other than %s confirms them, then an author other than %s writes the scenarios and an author who wrote none of them proposes the edit", c.ID, why, c.ID, c.OpenedBy, editor)
	case c.Status == CaseCriteria:
		return fmt.Sprintf("a publisher other than %s confirms the criteria of case %s (hash %s); carried scenarios this edit makes false are withdrawn before that, and an author who wrote none of the scenarios proposes the edit afterwards", c.OpenedBy, c.ID, c.CriteriaHash)
	case len(c.Scenarios) == 0:
		return fmt.Sprintf("case %s has no scenarios; an author other than %s writes them, then an author who wrote none of them proposes the edit", c.ID, editor)
	default:
		return fmt.Sprintf("an author who wrote none of the scenarios of case %s proposes the edit; %s wrote some of them and cannot", c.ID, editor)
	}
}

func latestVersion(ctx context.Context, tx pgx.Tx, tenantID, id string) (int, error) {
	var v int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM definitions WHERE tenant_id = $1 AND id = $2`, tenantID, id).Scan(&v); err != nil {
		return 0, fmt.Errorf("workflow: read latest version: %w", err)
	}
	return v, nil
}

// diagramPreview is what the draft's diagram does to the base version's: the
// answer an editor gets without a simulation, which would need the single
// judge on the simulation queue and a transaction held while it runs.
func (e *Engine) diagramPreview(ctx context.Context, q pgstore.Querier, tenantID, defID string, baseVer int, draft Definition) (diagram.Changes, error) {
	base, err := loadDefinition(ctx, q, tenantID, defID, baseVer)
	if err != nil {
		return diagram.Changes{}, err
	}
	var graphs [2]*diagram.Graph
	for i, d := range []Definition{base, draft} {
		agents, err := simAgentDefsQ(ctx, q, tenantID, d)
		if err != nil {
			return diagram.Changes{}, err
		}
		if graphs[i], err = DiagramOf(e.opts, d, agents); err != nil {
			return diagram.Changes{}, err
		}
	}
	return diagram.Compare(graphs[0], graphs[1]), nil
}

// simAgentDefsQ is simAgentDefs for a reader that is not in a transaction.
func simAgentDefsQ(ctx context.Context, q pgstore.Querier, tenantID string, def Definition) (map[string]Definition, error) {
	out := make(map[string]Definition, len(def.Agents))
	for name, version := range def.Agents {
		a, err := loadDefinition(ctx, q, tenantID, name, version)
		if err != nil {
			return nil, err
		}
		out[name] = a
	}
	return out, nil
}

// openDiagramCase opens the case an edit lands in and gives it what the base
// version was published with, if a case published it: the criteria (ids kept,
// so a scenario naming K2 still does), the interface and the scenarios, each
// scenario still by its writer and marked carried.
//
// The confirmation is deliberately not copied. A confirmed case never revises
// its criteria, so a criterion the edit makes false could never be corrected;
// a person confirms the copy again, which is also the moment they read it
// against the new diagram.
func (e *Engine) openDiagramCase(ctx context.Context, tx pgx.Tx, tenantID string, actor Actor, base Definition, steps []diagram.Step, edits []diagram.Edit) (Case, error) {
	src, err := scanCase(tx.QueryRow(ctx,
		`SELECT `+caseCols+` FROM authoring_cases
		 WHERE tenant_id = $1 AND definition_id = $2
		   AND id IN (SELECT case_id FROM proposals WHERE tenant_id = $1 AND status = 'published' AND published_version = $3)`,
		tenantID, base.ID, base.Version))
	carried := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Case{}, err
	}
	var crit []CaseCriterion
	var scen []CaseScenario
	var iface Interface
	var from *string
	if carried {
		crit, iface, from = slices.Clone(src.Criteria), src.Interface, &src.ID
		// The copy is confirmed afresh as a whole, so no criterion of it is
		// "added after the freeze" any more; the mark would tell a reader a
		// criterion escaped a confirmation this case has not had yet.
		for i := range crit {
			crit[i].AddedAfterFreeze = false
		}
		for _, s := range src.Scenarios {
			s.Carried = true
			scen = append(scen, s)
		}
	}
	if crit == nil {
		crit = []CaseCriterion{}
	}
	if scen == nil {
		scen = []CaseScenario{}
	}
	iface, _ = mergeRoles(iface, edits)
	if iface, err = normalizeInterface(iface); err != nil {
		return Case{}, err
	}
	critJSON, _ := json.Marshal(crit)
	ifaceJSON, _ := json.Marshal(iface)
	scenJSON, _ := json.Marshal(scen)
	var id string
	err = tx.QueryRow(ctx,
		`INSERT INTO authoring_cases (tenant_id, definition_id, base_version, intent, criteria, interface, criteria_hash, opened_by, scenarios, origin, carried_from)
		 VALUES ($1, $2, $3, $4, $5::json, $6::json, $7, $8, $9::json, 'diagram', $10) RETURNING id::text`,
		tenantID, base.ID, base.Version, diagramIntent(base, steps), string(critJSON), string(ifaceJSON),
		caseHashOf(OriginDiagram, crit, iface, scen), actor.Name, string(scenJSON), from).Scan(&id)
	if err != nil {
		return Case{}, fmt.Errorf("workflow: open diagram case: %w", err)
	}
	return scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, id))
}

// mergeRoles adds the roles the edits' add_approval steps name to an
// interface and says which were new. The scenario writer sees only the
// interface, so a role the diagram gained must be among its names.
func mergeRoles(in Interface, edits []diagram.Edit) (Interface, []string) {
	out := in
	out.Roles = slices.Clone(in.Roles)
	var added []string
	for _, ed := range edits {
		if ed.Op == diagram.OpAddApproval && ed.Role != "" && !slices.Contains(out.Roles, ed.Role) {
			out.Roles = append(out.Roles, ed.Role)
			added = append(added, ed.Role)
		}
	}
	return out, added
}

// diagramIntent says in German, the language of the tenant's customers, what
// the edit changes: the intent is what a person reads first when they are
// asked to confirm criteria for it.
func diagramIntent(base Definition, steps []diagram.Step) string {
	const ellipsis = "\n…"
	var b strings.Builder
	fmt.Fprintf(&b, "Änderung im Diagramm von %s (Version %d):", base.ID, base.Version)
	for _, s := range steps {
		// Apply words each step for a review (Label is what kind of change,
		// Was and Now its values); the node id says where, and is what the
		// diagram shows the person who made the edit.
		line := fmt.Sprintf("\n- %s (%s)", s.Label, s.Node)
		switch {
		case s.Was != "" && s.Now != "":
			line += fmt.Sprintf(": %s → %s", s.Was, s.Now)
		case s.Now != "":
			line += ": " + s.Now
		}
		if b.Len()+len(line)+len(ellipsis) > maxIntentBytes {
			b.WriteString(ellipsis)
			break
		}
		b.WriteString(line)
	}
	// An id or a label can be long on its own; the bound is hard because the
	// intent is stored in a case that OpenCase would have refused at this size.
	out := b.String()
	if len(out) > maxIntentBytes {
		out = strings.ToValidUTF8(out[:maxIntentBytes-len(ellipsis)], "") + ellipsis
	}
	return out
}

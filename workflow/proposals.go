package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// Authoring opts an engine into proposals (ADR-0034). A nil Options.Authoring
// is a host that never meant a proposal to name a pack.
type Authoring struct {
	// Packs are the packs (capabilities and effects) a proposed workflow may
	// name. A proposal is judged by scripted scenarios, so a pack outside the
	// host's own list would be code that reaches further than anyone chose
	// when the host was set up.
	Packs []string
	// Language is what the assistant writes workflows in, and what a draft is
	// in that does not say: a name of Options.Languages, or JavaScript if
	// empty. A workflow published in another language is translated by the
	// next draft; its running instances keep the version they have.
	Language string
}

// authoringLanguage is the language of drafts, by its full name.
func (e *Engine) authoringLanguage() string {
	if a := e.opts.Authoring; a != nil {
		return languageName(a.Language)
	}
	return LanguageJavaScript
}

// parseDraft is ParseDraft for a proposal: a draft without a language is in
// the one the host chose.
func (e *Engine) parseDraft(raw json.RawMessage) (Definition, error) {
	def, err := ParseDraft(raw)
	if err == nil && def.Kind == KindWorkflow && def.Language == "" {
		def.Language = e.authoringLanguage()
	}
	return def, err
}

// Proposal statuses.
const (
	ProposalChecking  = "checking"
	ProposalReady     = "ready"
	ProposalBlocked   = "blocked"
	ProposalPublished = "published"
	ProposalDeclined  = "declined"
	ProposalStale     = "stale"
)

// SignalChecked is what the engine sends the instance that opened the case
// when a proposal's check finished.
const SignalChecked = "authoring.checked"

const (
	// maxDraftBytes leaves room for the fields around the code, which the
	// workflow check bounds on its own.
	maxDraftBytes     = maxWorkflowCodeBytes + 64<<10
	maxSignalBlockers = 20
	maxDeclineReason  = 2000
)

// ProposalCheckArgs is the job that checks one proposal. The draft, the
// agents, the policy and the scenarios are read from the proposal's row: a
// retry on another process must judge exactly what was proposed.
type ProposalCheckArgs struct {
	ProposalID string `json:"proposal_id" river:"unique"`
}

func (ProposalCheckArgs) Kind() string { return "proposal_check" }

// InsertOpts puts the check on the simulation queue, where it shares workers
// with the runs it is made of and an agent never waits behind it.
func (ProposalCheckArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueueSimulations,
		MaxAttempts: simulationMaxAttempts,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			},
		},
	}
}

// Proposal is one revision of a draft for a case, as read.
type Proposal struct {
	ID         string `json:"id"`
	CaseID     string `json:"case_id"`
	Revision   int    `json:"revision"`
	ProposedBy string `json:"proposed_by"`
	Status     string `json:"status"`
	// BaseVersion is the version of the definition the draft is a change to
	// (0 for a new one). Publishing needs it to still be the latest.
	BaseVersion int    `json:"base_version"`
	CodeHash    string `json:"code_hash"`
	// Agents are the versions the draft calls, pinned when it was proposed.
	Agents           map[string]int `json:"agents"`
	Check            *ProposalCheck `json:"check,omitempty"`
	Failure          string         `json:"failure,omitempty"`
	PublishedVersion int            `json:"published_version,omitempty"`
	DecidedBy        string         `json:"decided_by,omitempty"`
	DecidedAt        *time.Time     `json:"decided_at,omitempty"`
	DeclineReason    string         `json:"decline_reason,omitempty"`
	CreatedAt        time.Time      `json:"created_at"`
	CheckedAt        *time.Time     `json:"checked_at,omitempty"`
	// DiagramEdit is the edit whose draft this is; empty for a draft someone
	// wrote.
	DiagramEdit string `json:"diagram_edit,omitempty"`
}

// proposalRow is a proposal with the snapshots the engine's own code reads and
// a reader never gets.
type proposalRow struct {
	Proposal
	tenantID   string
	definition string
	policy     string
	scenarios  []CaseScenario
}

const proposalCols = `id::text, tenant_id::text, case_id::text, revision, proposed_by, definition::text, agents::text, coalesce(policy::text, ''),
	scenarios::text, base_version, code_hash, status, coalesce(check_report::text, ''), coalesce(failure, ''), published_version,
	coalesce(decided_by, ''), decided_at, coalesce(decline_reason, ''), created_at, checked_at, coalesce(diagram_edit::text, '')`

func scanProposal(row pgx.Row) (proposalRow, error) {
	var p proposalRow
	var agents, scen, check string
	var pub *int
	err := row.Scan(&p.ID, &p.tenantID, &p.CaseID, &p.Revision, &p.ProposedBy, &p.definition, &agents, &p.policy,
		&scen, &p.BaseVersion, &p.CodeHash, &p.Status, &check, &p.Failure, &pub,
		&p.DecidedBy, &p.DecidedAt, &p.DeclineReason, &p.CreatedAt, &p.CheckedAt, &p.DiagramEdit)
	if errors.Is(err, pgx.ErrNoRows) {
		return proposalRow{}, ErrNotFound
	}
	if err != nil {
		return proposalRow{}, fmt.Errorf("workflow: read proposal: %w", err)
	}
	// Same zone as the case views: pgx would hand these back in the host's.
	p.CreatedAt = p.CreatedAt.UTC()
	for _, t := range []**time.Time{&p.CheckedAt, &p.DecidedAt} {
		if *t != nil {
			u := (*t).UTC()
			*t = &u
		}
	}
	if pub != nil {
		p.PublishedVersion = *pub
	}
	p.Agents = map[string]int{}
	if err := json.Unmarshal([]byte(agents), &p.Agents); err != nil {
		return proposalRow{}, fmt.Errorf("workflow: proposal %s is unreadable: %w", p.ID, err)
	}
	if err := json.Unmarshal([]byte(scen), &p.scenarios); err != nil {
		return proposalRow{}, fmt.Errorf("workflow: proposal %s is unreadable: %w", p.ID, err)
	}
	if check != "" {
		p.Check = &ProposalCheck{}
		if err := json.Unmarshal([]byte(check), p.Check); err != nil {
			return proposalRow{}, fmt.Errorf("workflow: proposal %s has an unreadable check: %w", p.ID, err)
		}
	}
	return p, nil
}

// lockProposal reads a tenant's proposal under its row lock. A publish, a
// decline and the end of a check all take it first, so they act in the order
// they got it.
func lockProposal(ctx context.Context, tx pgx.Tx, tenantID, id string) (proposalRow, error) {
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return proposalRow{}, err
	}
	return scanProposal(tx.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, id, tenantID))
}

// proposalByKey is the proposal a key made, ErrIdempotencyReuse when the key
// named another propose, ErrNotFound when none holds it.
func proposalByKey(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tenantID, key, kind, hash string) (proposalRow, error) {
	p, err := scanProposal(q.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE tenant_id = $1 AND idem_key = $2`, tenantID, key))
	if err != nil {
		return proposalRow{}, err
	}
	var oldKind, oldHash *string
	if err := q.QueryRow(ctx, `SELECT idem_kind, idem_hash FROM proposals WHERE id = $1`, p.ID).Scan(&oldKind, &oldHash); err != nil {
		return proposalRow{}, fmt.Errorf("workflow: read proposal key: %w", err)
	}
	if !sameRequest(oldKind, oldHash, kind, hash) {
		return proposalRow{}, ErrIdempotencyReuse
	}
	return p, nil
}

// Propose stores a draft as the next revision of a confirmed case and queues
// the engine's own check of it. Nothing the proposer says about the draft is
// believed: the check runs the scenarios, the obligations and the counter-tests
// itself.
//
// The scenarios must not be the proposer's. A draft judged only by tests its
// own author wrote proves what the author thought, which is what the second
// writer is there to break.
func (e *Engine) Propose(ctx context.Context, tenantID string, actor Actor, caseID string, draft json.RawMessage, idemKey string) (Proposal, error) {
	if err := authorOrAdmin(actor, "proposing a workflow"); err != nil {
		return Proposal{}, err
	}
	switch {
	case len(draft) == 0:
		return Proposal{}, invalidf("no draft: send the workflow definition (kind, code, agents, packs)")
	case len(draft) > maxDraftBytes:
		return Proposal{}, invalidf("the draft is %d bytes, over the %d a proposal may have", len(draft), maxDraftBytes)
	case len(idemKey) > maxIdempotencyKey:
		return Proposal{}, invalidf("the idempotency key is %d bytes, over the %d it may have", len(idemKey), maxIdempotencyKey)
	}
	def, err := e.parseDraft(draft)
	if err != nil {
		return Proposal{}, err
	}
	if def.Kind != KindWorkflow {
		return Proposal{}, invalidf("a proposal is for a workflow; set kind to %q", KindWorkflow)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, draft); err != nil {
		return Proposal{}, invalidf("the draft is not JSON: %v", err)
	}
	kind, hash := idemPrint("propose", []any{caseID, json.RawMessage(compact.Bytes())})
	return e.runPropose(ctx, tenantID, actor, caseID, idemKey, kind, hash, func(tx pgx.Tx, c Case) (string, error) {
		return e.proposeTx(ctx, tx, tenantID, actor, c, def, nil, idemKey, kind, hash)
	})
}

// runPropose is what every way of proposing shares: the refusals that do not
// depend on the draft, the case's lock, and a retry getting back the proposal
// its key made. do stores the proposal under that lock.
func (e *Engine) runPropose(ctx context.Context, tenantID string, actor Actor, caseID, idemKey, kind, hash string, do func(tx pgx.Tx, c Case) (string, error)) (Proposal, error) {
	var id string
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		// The scenario writer reads the criteria and never the code; one that
		// also proposed would have seen both.
		if err := refuseAgentWithPack(ctx, tx, tenantID, actor, "author.scenarios", "writes scenarios, so it does not propose the code they judge"); err != nil {
			return err
		}
		c, err := lockCase(ctx, tx, tenantID, caseID)
		if err != nil {
			return err
		}
		if idemKey != "" {
			// Before the state checks: a retry of a proposal that went through
			// must get it back even if the case has moved on since.
			prev, err := proposalByKey(ctx, tx, tenantID, idemKey, kind, hash)
			if err == nil {
				if prev.CaseID != c.ID {
					return ErrIdempotencyReuse
				}
				id = prev.ID
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		id, err = do(tx, c)
		return err
	})
	var pgErr *pgconn.PgError
	if idemKey != "" && errors.As(err, &pgErr) && pgErr.Code == "23505" {
		// A concurrent propose with the same key committed first; the retry's
		// answer is that proposal.
		prev, rerr := proposalByKey(ctx, e.pool, tenantID, idemKey, kind, hash)
		if errors.Is(rerr, ErrIdempotencyReuse) {
			return Proposal{}, rerr
		}
		if rerr != nil || prev.CaseID != caseID {
			return Proposal{}, err
		}
		return prev.Proposal, nil
	}
	if err != nil {
		return Proposal{}, err
	}
	p, err := scanProposal(e.pool.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE id = $1`, id))
	return p.Proposal, err
}

// proposeTx stores def as the next revision of a locked case and queues its
// check. Every rule of proposing lives here, so a draft that came out of a
// diagram edit passes exactly the ones a draft someone typed does: the case is
// confirmed, has scenarios, none of them the proposer's, and the draft is
// pinned and checked as a workflow. diagramEdit names the edit the draft is
// the result of; nil for one written by hand.
func (e *Engine) proposeTx(ctx context.Context, tx pgx.Tx, tenantID string, actor Actor, c Case, def Definition, diagramEdit *string, idemKey, kind, hash string) (string, error) {
	if c.Status != CaseConfirmed {
		return "", fmt.Errorf("%w: "+notConfirmedMsg, ErrState, c.ID)
	}
	if err := adoptCase(&def, c); err != nil {
		return "", err
	}
	if len(c.Scenarios) == 0 {
		return "", invalidf("case %s has no scenarios yet; a draft is checked by what scenarios show of it", c.ID)
	}
	for _, s := range c.Scenarios {
		if s.By == actor.Name {
			return "", fmt.Errorf("%w: %s wrote scenario %q; the scenarios that judge a draft come from another writer", ErrForbidden, actor.Name, s.Scenario.Name)
		}
	}
	pins, agentDefs, err := e.pinDraft(ctx, tx, tenantID, &def)
	if err != nil {
		return "", err
	}
	var policy string
	if err := tx.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, tenantID).Scan(&policy); err != nil {
		return "", fmt.Errorf("workflow: read policy: %w", err)
	}
	if _, err := parseTenantPolicy(json.RawMessage(policy)); err != nil {
		return "", err
	}
	snapshot, err := snapshotJSON(def, true, agentDefs)
	if err != nil {
		return "", err
	}
	pinning, _ := json.Marshal(pins)
	scen, err := json.Marshal(c.Scenarios)
	if err != nil {
		return "", err
	}
	var key, kindArg, hashArg *string
	if idemKey != "" {
		key, kindArg, hashArg = &idemKey, &kind, &hash
	}
	var id string
	err = tx.QueryRow(ctx,
		`INSERT INTO proposals (tenant_id, case_id, revision, proposed_by, definition, agents, policy, scenarios, base_version, code_hash, status, idem_key, idem_kind, idem_hash, diagram_edit)
		 SELECT $1, $2, coalesce(max(revision), 0) + 1, $3, $4::json, $5::json, $6::json, $7::json, $8, $9, 'checking', $10, $11, $12, $13
		 FROM proposals WHERE case_id = $2
		 RETURNING id::text`,
		tenantID, c.ID, actor.Name, string(snapshot), string(pinning), policy, string(scen), c.BaseVersion, def.CodeHash, key, kindArg, hashArg, diagramEdit).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("workflow: store proposal: %w", err)
	}
	// With the row: a proposal without a job would sit checking forever.
	if _, err := e.river.InsertTx(ctx, tx, ProposalCheckArgs{ProposalID: id}, nil); err != nil {
		return "", fmt.Errorf("workflow: enqueue proposal check: %w", err)
	}
	return id, nil
}

// ProposeDiagramDraft proposes the draft a case's latest diagram edit
// produced, by the same path and under the same rules as Propose. The caller
// names the code hash of the edit it read: a follow-up edit made since would
// otherwise be proposed unseen.
func (e *Engine) ProposeDiagramDraft(ctx context.Context, tenantID string, actor Actor, caseID, codeHash, idemKey string) (Proposal, error) {
	if err := authorOrAdmin(actor, "proposing a workflow"); err != nil {
		return Proposal{}, err
	}
	switch {
	case codeHash == "":
		return Proposal{}, invalidf("name the code hash of the edit you read (the code_hash of the case's latest edit), so a draft is never proposed unseen")
	case len(idemKey) > maxIdempotencyKey:
		return Proposal{}, invalidf("the idempotency key is %d bytes, over the %d it may have", len(idemKey), maxIdempotencyKey)
	}
	kind, hash := idemPrint("propose_edit", []any{caseID, codeHash})
	return e.runPropose(ctx, tenantID, actor, caseID, idemKey, kind, hash, func(tx pgx.Tx, c Case) (string, error) {
		if c.Origin != OriginDiagram {
			return "", fmt.Errorf("%w: case %s is not a diagram case; propose a draft of your own", ErrState, c.ID)
		}
		last, err := scanDiagramEdit(tx.QueryRow(ctx, `SELECT `+diagramEditCols+` FROM diagram_edits WHERE case_id = $1 ORDER BY seq DESC LIMIT 1`, c.ID))
		if err != nil {
			return "", fmt.Errorf("workflow: case %s has no edit to propose: %w", c.ID, err)
		}
		if last.CodeHash != codeHash {
			return "", fmt.Errorf("%w: case %s holds a newer draft than the one you read; read it with case_diagram (or GET /v1/authoring/cases/%s/diagram) and try again", ErrState, c.ID, c.ID)
		}
		if latest, err := latestVersion(ctx, tx, tenantID, c.DefinitionID); err != nil {
			return "", err
		} else if latest != c.BaseVersion {
			return "", fmt.Errorf("%w: version %d of %s was published since you loaded version %d; reload the diagram and edit again", ErrState, latest, c.DefinitionID, c.BaseVersion)
		}
		// One draft is one proposal while it is being checked or waits to be
		// published: a second request for it is the first one's answer.
		var open string
		err = tx.QueryRow(ctx, `SELECT id::text FROM proposals WHERE diagram_edit = $1 AND status IN ('checking', 'ready') ORDER BY revision DESC LIMIT 1`, last.ID).Scan(&open)
		if err == nil {
			return open, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("workflow: read proposals of the edit: %w", err)
		}
		def, err := ParseDraft(last.Definition)
		if err != nil {
			return "", fmt.Errorf("workflow: diagram edit %s is unreadable: %w", last.ID, err)
		}
		return e.proposeTx(ctx, tx, tenantID, actor, c, def, &last.ID, idemKey, kind, hash)
	})
}

// adoptCase gives a draft the id of the case's definition. A draft that named
// no id is for the case's; one that named another is a mistake to report, not
// a workflow to publish under a different name.
func adoptCase(def *Definition, c Case) error {
	if def.ID != draftID && def.ID != c.DefinitionID {
		return invalidf("the draft is for %s, but case %s is for %s", def.ID, c.ID, c.DefinitionID)
	}
	def.ID = c.DefinitionID
	return nil
}

// pinDraft is what a draft must pass to be proposed, short of the case's own
// rules: its packs, its script, and the agents it calls, pinned now and stored
// as name@version (a bare name would mean the latest at publish, and a check
// against @1 must not publish against @2). One function for the proposal and
// for the assistant's checkWorkflow, so a draft that checks green is not one
// the proposal then refuses. def is updated in place with the pins and the
// code hash.
func (e *Engine) pinDraft(ctx context.Context, tx pgx.Tx, tenantID string, def *Definition) (map[string]int, map[string]Definition, error) {
	if err := e.checkProposalPacks(def.Packs); err != nil {
		return nil, nil, err
	}
	if err := CheckDefinitionWith(e.opts, *def); err != nil {
		return nil, nil, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, def.ID, err)
	}
	pins, err := pinAgents(ctx, tx, tenantID, def.Agents)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, def.ID, err)
	}
	def.Agents = pins
	def.CodeHash = CodeHash(def.Code)
	agentDefs, err := simAgentDefs(ctx, tx, tenantID, *def)
	if err != nil {
		return nil, nil, err
	}
	// An agent the workflow calls reaches through its own packs, so the
	// host's list binds those too: a draft that named no pack could
	// otherwise call an agent that has them all.
	for _, name := range slices.Sorted(maps.Keys(agentDefs)) {
		if err := e.checkProposalPacks(agentDefs[name].Packs); err != nil {
			return nil, nil, invalidf("agent %s@%d: %v", name, agentDefs[name].Version, err)
		}
	}
	return pins, agentDefs, nil
}

// checkProposalPacks refuses packs the host did not list for authoring, and
// the two authoring packs themselves: a draft that could write drafts would
// let an assistant widen its own reach.
func (e *Engine) checkProposalPacks(packs []string) error {
	var allowed []string
	if e.opts.Authoring != nil {
		allowed = e.opts.Authoring.Packs
	}
	for _, p := range packs {
		if p == "author" || p == "author.scenarios" {
			return invalidf("a proposed workflow cannot use the pack %q", p)
		}
		if !slices.Contains(allowed, p) {
			list := "none"
			if len(allowed) > 0 {
				list = strings.Join(allowed, ", ")
			}
			return invalidf("the pack %q is not one a proposal may name; the host allows: %s", p, list)
		}
	}
	return checkPacks(e.opts, packs)
}

// proposalCheckWorker runs the engine's check of one proposal.
type proposalCheckWorker struct {
	river.WorkerDefaults[ProposalCheckArgs]
	e *Engine
}

func (w *proposalCheckWorker) NextRetry(job *river.Job[ProposalCheckArgs]) time.Time {
	return time.Now().Add(time.Duration(job.Attempt) * time.Second)
}

func (w *proposalCheckWorker) Work(ctx context.Context, job *river.Job[ProposalCheckArgs]) error {
	err := w.e.checkProposalJob(ctx, job.Args.ProposalID, job.Attempt >= job.MaxAttempts)
	if errors.Is(err, ErrNotFound) {
		// The tenant (and the proposal with it) was deleted.
		return river.JobCancel(err)
	}
	return err
}

// checkProposalJob judges the stored proposal and records the verdict. last
// says no retry follows, so a check that cannot be carried out is recorded as
// blocked with its reason, not retried into silence. The record is written
// only if the proposal is still checking, so a retried job, a duplicate and a
// decline that came first all leave one answer.
func (e *Engine) checkProposalJob(ctx context.Context, proposalID string, last bool) (err error) {
	p, err := scanProposal(e.pool.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE id = $1`, proposalID))
	if err != nil {
		return err
	}
	if p.Status != ProposalChecking {
		return nil
	}
	c, err := scanCase(e.pool.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, p.CaseID))
	if err != nil {
		return err
	}
	if h := e.hooks.duringProposalCheck; h != nil {
		h(ctx)
	}
	pc, err := e.runProposalCheck(ctx, p, c)
	if err != nil {
		// On the last attempt whatever ctx says: a check that ran into the
		// job's own timeout is exactly the one that must not stay checking.
		if !last {
			return err
		}
		e.log.Error("workflow: proposal check failed and will not be retried", "proposal", p.ID, "error", err)
		return e.finishProposal(ctx, p, ProposalBlocked, nil, fmt.Sprintf("the check could not be carried out: %v", err))
	}
	return e.finishProposal(ctx, p, pc.Status, pc, "")
}

func (e *Engine) runProposalCheck(ctx context.Context, p proposalRow, c Case) (pc *ProposalCheck, err error) {
	defer func() {
		if r := recover(); r != nil {
			pc, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	doc, agents, err := readSnapshot(p.definition)
	if err != nil {
		return nil, fmt.Errorf("stored definition: %w", err)
	}
	scenarios := make([]*scenario.Scenario, len(p.scenarios))
	for i, s := range p.scenarios {
		scenarios[i] = s.Scenario
	}
	// The case's criteria as they are now: one added after confirmation needs
	// a scenario like any other, and a retry sees the same list unless a person
	// added one in between, which makes the check stricter and never weaker.
	criteria := make([]Criterion, len(c.Criteria))
	for i, k := range c.Criteria {
		criteria[i] = Criterion{ID: k.ID, Text: k.Text}
	}
	return CheckProposal(ctx, *withSimDefaults(e.opts), CheckInput{
		Definition: doc.definition(), Agents: agents, Policy: json.RawMessage(p.policy), Scenarios: scenarios, Criteria: criteria,
		Deadline: e.proposalCheckDeadline(),
	})
}

// finishProposal records a verdict and tells the owner, in one transaction.
func (e *Engine) finishProposal(ctx context.Context, p proposalRow, status string, pc *ProposalCheck, failure string) error {
	// Its own context: the job's may be the thing that ran out, and a finished
	// check is worth the few milliseconds to write.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var report any
	blockers := []string{}
	if pc != nil {
		b, err := json.Marshal(pc)
		if err != nil {
			return err
		}
		report = string(b)
		blockers = pc.Blockers
	}
	if failure != "" {
		blockers = []string{failure}
	}
	return e.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE proposals SET status = $2, check_report = $3::json, failure = nullif($4, ''), checked_at = now()
			 WHERE id = $1 AND status = 'checking'`, p.ID, status, report, failure)
		if err != nil {
			return fmt.Errorf("workflow: store check: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		c, err := lockCase(ctx, tx, p.tenantID, p.CaseID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(blockers) > maxSignalBlockers {
			blockers = blockers[:maxSignalBlockers]
		}
		payload, _ := json.Marshal(map[string]any{"proposal": p.ID, "status": status, "blockers": blockers})
		return e.signalOwner(ctx, tx, p.tenantID, c, SignalChecked, payload, authoringKeyPrefix+p.ID+":checked", Actor{Name: "engine"})
	})
}

// Proposal reads one proposal of the tenant.
func (e *Engine) Proposal(ctx context.Context, tenantID string, actor Actor, id string) (Proposal, error) {
	if err := requireRole(actor, "reading a proposal", AuthorRole, PublisherRole); err != nil {
		return Proposal{}, err
	}
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return Proposal{}, err
	}
	p, err := scanProposal(e.pool.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE id = $1 AND tenant_id = $2`, id, tenantID))
	return p.Proposal, err
}

// Proposals lists a case's proposals, newest revision first.
func (e *Engine) Proposals(ctx context.Context, tenantID string, actor Actor, caseID string) ([]Proposal, error) {
	if err := requireRole(actor, "listing proposals", AuthorRole, PublisherRole); err != nil {
		return nil, err
	}
	return e.proposalsOf(ctx, tenantID, caseID)
}

func (e *Engine) proposalsOf(ctx context.Context, tenantID, caseID string) ([]Proposal, error) {
	if err := notFoundIfNotUUID(tenantID, caseID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx, `SELECT `+proposalCols+` FROM proposals WHERE tenant_id = $1 AND case_id = $2 ORDER BY revision DESC LIMIT $3`,
		tenantID, caseID, maxPage)
	if err != nil {
		return nil, fmt.Errorf("workflow: list proposals: %w", err)
	}
	defer rows.Close()
	out := []Proposal{}
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p.Proposal)
	}
	return out, rows.Err()
}

// PublishProposal makes a ready proposal the next version of its definition.
// Everything happens in one transaction: the proposal is locked, the base is
// checked under the definition's own lock, and the version and the proposal's
// new state commit together.
//
// A person publishes: the role is publisher, the actor is not the proposer,
// and a holder of author never publishes whatever else it holds.
func (e *Engine) PublishProposal(ctx context.Context, tenantID string, actor Actor, id string) (Proposal, error) {
	if err := requireRole(actor, "publishing a proposal", PublisherRole); err != nil {
		return Proposal{}, err
	}
	if hasRole(actor, AuthorRole) {
		return Proposal{}, fmt.Errorf("%w: a principal that writes workflows does not publish them", ErrForbidden)
	}
	var stale error
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		p, err := lockProposal(ctx, tx, tenantID, id)
		if err != nil {
			return err
		}
		if actor.Name == p.ProposedBy {
			return fmt.Errorf("%w: %s proposed this; another person publishes it", ErrForbidden, actor.Name)
		}
		c, err := lockCase(ctx, tx, tenantID, p.CaseID)
		if err != nil {
			return err
		}
		// Before the state checks, so the refusal is the same whatever the
		// proposal's state is.
		if err := refuseDiagramEditor(ctx, tx, c, actor); err != nil {
			return err
		}
		if p.Status != ProposalReady {
			return fmt.Errorf("%w: proposal %s is %s; only a ready proposal is published", ErrState, p.ID, p.Status)
		}
		if c.Status == CaseClosed {
			return fmt.Errorf("%w: case %s is closed", ErrState, c.ID)
		}
		// The check judged the criteria the case had then. One added since has
		// no scenario behind it, and confirming a proposal means every
		// criterion was shown to hold.
		for _, k := range c.Criteria {
			if !slices.ContainsFunc(p.Check.Criteria, func(cc CriterionCheck) bool { return cc.ID == k.ID }) {
				return fmt.Errorf("%w: criterion %s was added after the check; propose again", ErrState, k.ID)
			}
		}
		doc, _, err := readSnapshot(p.definition)
		if err != nil {
			return fmt.Errorf("workflow: proposal %s is unreadable: %w", p.ID, err)
		}
		d := doc.definition()
		// The lock putDefinitionTx takes, taken first (it is held to the end of
		// the transaction, so taking it again there is free): the check that no
		// version came in since the base and the insert of the next one are one
		// decision. Without it two publishers could both pass the check.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID+"/"+d.ID); err != nil {
			return err
		}
		var latest int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM definitions WHERE tenant_id = $1 AND id = $2`, tenantID, d.ID).Scan(&latest); err != nil {
			return err
		}
		if latest != p.BaseVersion {
			// Marked here and answered after the commit: an error would roll
			// back the very mark that stops this proposal being tried again.
			if _, err := tx.Exec(ctx, `UPDATE proposals SET status = 'stale' WHERE id = $1`, p.ID); err != nil {
				return err
			}
			stale = fmt.Errorf("%w: version %d of %s was published since this proposal was made on version %d; propose again", ErrState, latest, d.ID, p.BaseVersion)
			return nil
		}
		// What a draft cannot say, and a publish must not lose: the base's
		// triggers and its watch.
		if p.BaseVersion > 0 {
			base, err := loadDefinition(ctx, tx, tenantID, d.ID, p.BaseVersion)
			if err != nil {
				return err
			}
			d.Triggers, d.WatchCount = base.Triggers, base.WatchCount
		}
		d.Agents = p.Agents
		out, err := e.putDefinitionTx(ctx, tx, tenantID, d)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE proposals SET status = 'published', published_version = $2, decided_by = $3, decided_at = now() WHERE id = $1`,
			p.ID, out.Version, actor.Name); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE authoring_cases SET status = 'closed', updated_at = now() WHERE id = $1`, p.CaseID)
		return err
	})
	if err != nil {
		return Proposal{}, err
	}
	if stale != nil {
		return Proposal{}, stale
	}
	return e.Proposal(ctx, tenantID, actor, id)
}

// refuseDiagramEditor keeps whoever changed a workflow in its diagram from
// publishing the change. A diagram edit changes exactly the controls (who
// approves, above what, by when), and the author rule does not reach an admin
// or a CLI principal, who hold no author role yet can make the edit: without
// this the editor could publish what another author merely proposed. It holds
// for every proposal of a diagram case, not only the one a diagram edit
// produced, since a hand-written draft in that case is still the edit's case.
// The record cannot tell two tokens of one person apart; the limit is stated
// in ADR-0037, and the names of both stay on the case.
func refuseDiagramEditor(ctx context.Context, tx pgx.Tx, c Case, actor Actor) error {
	if c.Origin != OriginDiagram {
		return nil
	}
	var editor bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM diagram_edits WHERE case_id = $1 AND by_name = $2)`, c.ID, actor.Name).Scan(&editor); err != nil {
		return fmt.Errorf("workflow: read diagram editors: %w", err)
	}
	switch {
	case editor:
		return fmt.Errorf("%w: a principal that edited this workflow in the diagram does not publish it; ask another publisher", ErrForbidden)
	case actor.Name == c.OpenedBy:
		return fmt.Errorf("%w: a principal that opened this diagram case does not publish it; ask another publisher", ErrForbidden)
	}
	return nil
}

// DeclineProposal records that a person will not publish a proposal. The case
// stays open: the author may propose again.
func (e *Engine) DeclineProposal(ctx context.Context, tenantID string, actor Actor, id, reason string) (Proposal, error) {
	if err := requireRole(actor, "declining a proposal", PublisherRole); err != nil {
		return Proposal{}, err
	}
	if hasRole(actor, AuthorRole) {
		return Proposal{}, fmt.Errorf("%w: a principal that writes workflows does not decline them", ErrForbidden)
	}
	reason = strings.TrimSpace(reason)
	switch {
	case reason == "":
		return Proposal{}, invalidf("a decline needs a reason: the author reads it")
	case len(reason) > maxDeclineReason:
		return Proposal{}, invalidf("the reason is %d bytes, over the %d allowed", len(reason), maxDeclineReason)
	}
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		p, err := lockProposal(ctx, tx, tenantID, id)
		if err != nil {
			return err
		}
		if p.Status == ProposalPublished || p.Status == ProposalDeclined {
			return fmt.Errorf("%w: proposal %s is %s", ErrState, p.ID, p.Status)
		}
		_, err = tx.Exec(ctx,
			`UPDATE proposals SET status = 'declined', decline_reason = $2, decided_by = $3, decided_at = now() WHERE id = $1`,
			p.ID, reason, actor.Name)
		return err
	})
	if err != nil {
		return Proposal{}, err
	}
	return e.Proposal(ctx, tenantID, actor, id)
}

// storyOf tells a run the way a person reads it: the stages it reached, who
// was asked and what they answered, what it did to the world, and how it
// ended. Names and answers only; never code.
func storyOf(r scenario.Result) string {
	var parts []string
	if len(r.Stages) > 0 {
		parts = append(parts, strings.Join(r.Stages, " → "))
	}
	for _, a := range r.Approvals {
		// An approval the scenario gave no answer to is exactly the run that
		// waits; a bare colon read as a lost value, not as "nobody answered".
		who, answer := strings.Join(a.Roles, "/"), a.Answer
		if who == "" {
			who = "(no approver role named)"
		}
		if answer == "" {
			answer = "no answer, the run waits"
		}
		parts = append(parts, fmt.Sprintf("approval by %s: %s", who, answer))
	}
	var effects []string
	for _, ef := range r.Effects {
		effects = append(effects, ef.Name)
	}
	if len(effects) > 0 {
		parts = append(parts, "effects: "+strings.Join(effects, ", "))
	}
	parts = append(parts, "ended "+r.Status)
	return strings.Join(parts, "; ")
}

// sweepProposals ends the checks nothing will finish: a proposal still
// checking with no live job, long enough after it was made that a job just
// inserted cannot explain it. River's rescuer may discard a job whose worker
// died on its last attempt, and then no one is left to say the check failed.
func (e *Engine) sweepProposals(ctx context.Context) (int, error) {
	rows, err := e.pool.Query(ctx,
		`SELECT p.id::text FROM proposals p
		 WHERE p.status = 'checking' AND p.created_at < $1
		   AND NOT EXISTS (SELECT 1 FROM river_job j WHERE j.kind = 'proposal_check' AND j.args->>'proposal_id' = p.id::text AND `+liveJob+`)
		 ORDER BY p.created_at LIMIT 100`, e.now().Add(-e.opts.JobTimeout))
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		p, err := scanProposal(e.pool.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE id = $1`, id))
		if err != nil {
			return n, err
		}
		if err := e.finishProposal(ctx, p, ProposalBlocked, nil, "check did not finish"); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// proposalCheckDeadline is the check's own time: below the job's limit, so the
// check ends itself with a reason instead of being cancelled with none.
func (e *Engine) proposalCheckDeadline() time.Duration {
	return min(defaultCheckDeadline, e.opts.JobTimeout*4/5)
}

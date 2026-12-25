package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// The roles of authoring. They are separate on purpose: the one that writes
// (author) is the one that must not release, and the one that releases
// (publisher) is a person. CreatePrincipal refuses to put them on one
// principal, so a token cannot propose and publish its own proposal.
const (
	AuthorRole    = "author"
	PublisherRole = "publisher"
)

// agentActorPrefix is how an in-process assistant names itself: "agent:" and
// its instance id. CreatePrincipal refuses the prefix, so a name that has it
// is an agent and nothing else.
const agentActorPrefix = "agent:"

// Case statuses.
const (
	CaseCriteria  = "criteria"
	CaseConfirmed = "confirmed"
	CaseClosed    = "closed"
)

// Signals the engine sends the instance that opened a case.
const (
	SignalCriteria = "authoring.criteria"
	// authoringKeyPrefix and authoringSignalPrefix belong to the engine: a
	// sender that could use them could take the key or the buffer the
	// confirmation needs, and a workflow could not tell its word from the
	// engine's.
	authoringKeyPrefix    = "authoring:"
	authoringSignalPrefix = "authoring."
	// SourceEngine marks a signal the engine sent itself.
	SourceEngine = "engine"
)

const (
	maxCriteria       = 50
	maxCriterionBytes = 500
	maxIntentBytes    = 4000
	maxInterfaceNames = 100
	maxNameBytes      = 100
	maxInterfaceBytes = 16 << 10
	maxCaseScenarios  = 100
)

// ErrCriteriaChanged is a confirmation of criteria that are no longer the ones
// the person saw: they confirm what they read, so the answer is a conflict and
// not a silent confirmation of something else.
var ErrCriteriaChanged = fmt.Errorf("%w: the criteria changed since you read them; read them again and confirm the hash you saw", ErrState)

// Criterion as stored in a case. The check's Criterion (ID, Text) is the part
// the judgment needs; the rest is the record a person reads.
type CaseCriterion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	// AddedAfterFreeze marks a criterion that was added once a person had
	// confirmed the others: the confirmation does not cover it.
	AddedAfterFreeze bool   `json:"added_after_freeze,omitempty"`
	AddedBy          string `json:"added_by"`
}

// Interface is the names a scenario may use, so a writer that must not see
// code still knows what the workflow takes and calls. Its shape is checked,
// not its truth: the proposal check is what compares it with the code.
type Interface struct {
	Input   json.RawMessage `json:"input,omitempty"`
	Agents  []string        `json:"agents"`
	Signals []string        `json:"signals"`
	Stages  []string        `json:"stages"`
	Roles   []string        `json:"roles"`
	Effects []string        `json:"effects"`
	// Edits are the fields a person may change in a review(): a scenario that
	// answers with a change has to name them.
	Edits []string `json:"edits,omitempty"`
}

// CaseScenario is a scenario in a case, with who wrote it and when: the
// proposer must not be among the writers.
type CaseScenario struct {
	By       string             `json:"by"`
	At       time.Time          `json:"at"`
	Scenario *scenario.Scenario `json:"scenario"`
	// Carried marks a scenario a diagram case inherited with its criteria.
	// By stays the original writer: the proposer-is-not-a-writer rule must
	// keep judging the person who wrote it, not whoever opened the case.
	Carried bool `json:"carried,omitempty"`
}

// WithdrawnScenario is a carried scenario an author took out of a diagram
// case before its criteria were confirmed.
type WithdrawnScenario struct {
	Name string    `json:"name"`
	By   string    `json:"by"`
	At   time.Time `json:"at"`
}

// Case origins.
const (
	OriginCode    = "code"
	OriginDiagram = "diagram"
)

// Case is an authoring case as read.
type Case struct {
	ID            string          `json:"id"`
	DefinitionID  string          `json:"definition_id"`
	BaseVersion   int             `json:"base_version"`
	Intent        string          `json:"intent"`
	Criteria      []CaseCriterion `json:"criteria"`
	Interface     Interface       `json:"interface"`
	CriteriaHash  string          `json:"criteria_hash"`
	Status        string          `json:"status"`
	OpenedBy      string          `json:"opened_by"`
	OwnerInstance string          `json:"owner_instance,omitempty"`
	ConfirmedBy   string          `json:"confirmed_by,omitempty"`
	ConfirmedAt   *time.Time      `json:"confirmed_at,omitempty"`
	Scenarios     []CaseScenario  `json:"scenarios"`
	// Origin is OriginDiagram for a case a diagram edit opened. CarriedFrom is
	// the case whose criteria, interface and scenarios it inherited, empty
	// when the base version was not published through a case.
	Origin      string              `json:"origin"`
	CarriedFrom string              `json:"carried_from,omitempty"`
	Withdrawn   []WithdrawnScenario `json:"withdrawn"`
	CreatedAt   time.Time           `json:"created_at"`
	UpdatedAt   time.Time           `json:"updated_at"`
}

// OpenCaseSpec is what a case starts with. Criteria are plain texts: the
// engine numbers them K1, K2, ..., so an id means the same wherever it is
// quoted and a writer cannot pick one that collides.
type OpenCaseSpec struct {
	DefinitionID string
	Intent       string
	Criteria     []string
	Interface    Interface
	// IdempotencyKey makes a retried open the same case.
	IdempotencyKey string
}

func hasRole(a Actor, role string) bool { return slices.Contains(a.Roles, role) }

// requireRole is the engine's own guard. The API checks roles too, but an
// assistant runs in-process and never passes the API, so a method that relied
// on the route would be open to exactly the caller it is meant to bind.
func requireRole(a Actor, what string, roles ...string) error {
	if a.Admin || slices.ContainsFunc(roles, func(r string) bool { return hasRole(a, r) }) {
		return nil
	}
	return fmt.Errorf("%w: %s needs the role %s", ErrForbidden, what, strings.Join(roles, " or "))
}

func authorOrAdmin(a Actor, what string) error { return requireRole(a, what, AuthorRole) }

// normalizeInterface bounds and canonicalizes an interface so its hash does
// not depend on how the caller spelled the same names.
func normalizeInterface(in Interface) (Interface, error) {
	out := Interface{}
	for _, f := range []struct {
		name string
		src  []string
		dst  *[]string
	}{
		{"agents", in.Agents, &out.Agents}, {"signals", in.Signals, &out.Signals}, {"stages", in.Stages, &out.Stages},
		{"roles", in.Roles, &out.Roles}, {"effects", in.Effects, &out.Effects}, {"edits", in.Edits, &out.Edits},
	} {
		*f.dst = []string{}
		if len(f.src) > maxInterfaceNames {
			return Interface{}, invalidf("interface.%s lists %d names, over the %d allowed", f.name, len(f.src), maxInterfaceNames)
		}
		for _, n := range f.src {
			if n == "" || len(n) > maxNameBytes || strings.ContainsFunc(n, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
				return Interface{}, invalidf("interface.%s: %q is not a name (1 to %d characters, no control characters)", f.name, n, maxNameBytes)
			}
			if !slices.Contains(*f.dst, n) {
				*f.dst = append(*f.dst, n)
			}
		}
	}
	if len(in.Input) > 0 {
		if len(in.Input) > maxInterfaceBytes {
			return Interface{}, invalidf("interface.input is %d bytes, over the %d allowed", len(in.Input), maxInterfaceBytes)
		}
		canon, err := canonicalPayload(in.Input)
		if err != nil {
			return Interface{}, invalidf("interface.input must be JSON: %v", err)
		}
		out.Input = canon
	}
	return out, nil
}

func checkCriterionTexts(texts []string) error {
	for i, t := range texts {
		switch {
		case strings.TrimSpace(t) == "":
			return invalidf("criterion %d is empty; say what must hold, in one sentence", i+1)
		case len(t) > maxCriterionBytes:
			return invalidf("criterion %d is %d bytes, over the %d allowed; split it", i+1, len(t), maxCriterionBytes)
		}
	}
	return nil
}

func criteriaHash(c []CaseCriterion, in Interface) string {
	return criteriaHashWith(c, in, nil)
}

// caseHash is the hash a person confirms. For a diagram case it also covers
// which carried scenarios remain: withdrawing one is a change to what judges
// the draft, so a confirmation read before it must not hold after it. The
// names are appended only when there are some, so the hash of every case that
// carries none (all code cases) is the one it always was.
func caseHash(c Case) string {
	return caseHashOf(c.Origin, c.Criteria, c.Interface, c.Scenarios)
}

func caseHashOf(origin string, crit []CaseCriterion, in Interface, scen []CaseScenario) string {
	var carried []string
	if origin == OriginDiagram {
		for _, s := range scen {
			if s.Carried {
				carried = append(carried, s.Scenario.Name)
			}
		}
	}
	return criteriaHashWith(crit, in, carried)
}

func criteriaHashWith(c []CaseCriterion, in Interface, carried []string) string {
	// The structs marshal in field order and the interface is canonical, so
	// the same content gives the same hash whoever sent it.
	var v any = struct {
		Criteria  []CaseCriterion `json:"criteria"`
		Interface Interface       `json:"interface"`
	}{c, in}
	if len(carried) > 0 {
		// Sorted: the order a scenario was stored in is not something a
		// person confirmed.
		carried = slices.Sorted(slices.Values(carried))
		v = struct {
			Criteria  []CaseCriterion `json:"criteria"`
			Interface Interface       `json:"interface"`
			Carried   []string        `json:"carried"`
		}{c, in, carried}
	}
	b, err := json.Marshal(v)
	if err != nil {
		panic("workflow: criteria hash: " + err.Error())
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func numbered(texts []string, from int, by string, afterFreeze bool) []CaseCriterion {
	out := make([]CaseCriterion, 0, len(texts))
	for i, t := range texts {
		out = append(out, CaseCriterion{ID: fmt.Sprintf("K%d", from+i+1), Text: strings.TrimSpace(t), AddedAfterFreeze: afterFreeze, AddedBy: by})
	}
	return out
}

const caseCols = `id::text, definition_id, base_version, intent, criteria::text, interface::text, criteria_hash, status,
	opened_by, coalesce(owner_instance::text, ''), coalesce(confirmed_by, ''), confirmed_at, scenarios::text,
	origin, coalesce(carried_from::text, ''), withdrawn::text, created_at, updated_at`

func scanCase(row pgx.Row) (Case, error) {
	var c Case
	var crit, iface, scen, wd string
	err := row.Scan(&c.ID, &c.DefinitionID, &c.BaseVersion, &c.Intent, &crit, &iface, &c.CriteriaHash, &c.Status,
		&c.OpenedBy, &c.OwnerInstance, &c.ConfirmedBy, &c.ConfirmedAt, &scen, &c.Origin, &c.CarriedFrom, &wd, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Case{}, ErrNotFound
	}
	if err != nil {
		return Case{}, fmt.Errorf("workflow: read case: %w", err)
	}
	// pgx hands timestamptz back in the server's local zone; the views must
	// read the same whichever zone the database or host runs in.
	c.CreatedAt, c.UpdatedAt = c.CreatedAt.UTC(), c.UpdatedAt.UTC()
	if c.ConfirmedAt != nil {
		t := c.ConfirmedAt.UTC()
		c.ConfirmedAt = &t
	}
	c.Criteria, c.Scenarios, c.Withdrawn = []CaseCriterion{}, []CaseScenario{}, []WithdrawnScenario{}
	for _, f := range []struct {
		src string
		dst any
	}{{crit, &c.Criteria}, {iface, &c.Interface}, {scen, &c.Scenarios}, {wd, &c.Withdrawn}} {
		if err := json.Unmarshal([]byte(f.src), f.dst); err != nil {
			return Case{}, fmt.Errorf("workflow: case %s is unreadable: %w", c.ID, err)
		}
	}
	return c, nil
}

// lockCase reads a tenant's case under its row lock. Every change to a case
// takes it first, so two writers act in the order they got the lock and a
// confirmation cannot interleave with a revision.
func lockCase(ctx context.Context, tx pgx.Tx, tenantID, id string) (Case, error) {
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return Case{}, err
	}
	return scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, id, tenantID))
}

func storeCriteria(ctx context.Context, tx pgx.Tx, c Case) error {
	crit, err := json.Marshal(c.Criteria)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx,
		`UPDATE authoring_cases SET criteria = $2::json, criteria_hash = $3, updated_at = now() WHERE id = $1`,
		c.ID, string(crit), c.CriteriaHash)
	return err
}

// agentOwnerOf is the workflow instance an assistant belongs to: the parent of
// the agent that is calling. It is the instance to tell when a person has
// confirmed. A caller that is not an agent has none.
func agentOwnerOf(ctx context.Context, tx pgx.Tx, tenantID string, a Actor) (string, error) {
	id, ok := strings.CutPrefix(a.Name, agentActorPrefix)
	if !ok || notFoundIfNotUUID(id) != nil {
		return "", nil
	}
	var parent *string
	err := tx.QueryRow(ctx, `SELECT parent_id::text FROM agents WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&parent)
	if errors.Is(err, pgx.ErrNoRows) || parent == nil {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("workflow: read caller: %w", err)
	}
	return *parent, nil
}

// OpenCase starts a case for a definition: its intent, its criteria and the
// interface a scenario may use. Nothing else exists yet; code and scenarios
// come after a person has confirmed the criteria.
func (e *Engine) OpenCase(ctx context.Context, tenantID string, actor Actor, spec OpenCaseSpec) (Case, error) {
	if err := authorOrAdmin(actor, "opening a case"); err != nil {
		return Case{}, err
	}
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return Case{}, err
	}
	switch {
	case spec.DefinitionID == "" || len(spec.DefinitionID) > 200:
		return Case{}, invalidf("a case needs the id of the definition it is for")
	case strings.TrimSpace(spec.Intent) == "":
		return Case{}, invalidf("a case needs an intent: what the workflow is for, in a few sentences")
	case len(spec.Intent) > maxIntentBytes:
		return Case{}, invalidf("the intent is %d bytes, over the %d allowed", len(spec.Intent), maxIntentBytes)
	case len(spec.Criteria) > maxCriteria:
		return Case{}, invalidf("%d criteria, over the %d allowed; a case that needs more is two cases", len(spec.Criteria), maxCriteria)
	case len(spec.IdempotencyKey) > maxIdempotencyKey:
		return Case{}, invalidf("the idempotency key is %d bytes, over the %d it may have", len(spec.IdempotencyKey), maxIdempotencyKey)
	}
	if err := checkCriterionTexts(spec.Criteria); err != nil {
		return Case{}, err
	}
	iface, err := normalizeInterface(spec.Interface)
	if err != nil {
		return Case{}, err
	}
	var out Case
	kind, hash := idemPrint("open", []any{spec.DefinitionID, strings.TrimSpace(spec.Intent), spec.Criteria, iface})
	err = e.withTx(ctx, func(tx pgx.Tx) error {
		var idem *string
		if spec.IdempotencyKey != "" {
			idem = &spec.IdempotencyKey
			// A retry of an open that went through gets that case back. Only
			// the same definition counts: a key reused for another case is a
			// mistake the caller should hear about.
			prev, err := e.caseByKey(ctx, tx, tenantID, spec.IdempotencyKey, kind, hash)
			if err == nil {
				out = prev
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		owner, err := agentOwnerOf(ctx, tx, tenantID, actor)
		if err != nil {
			return err
		}
		var base int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM definitions WHERE tenant_id = $1 AND id = $2`,
			tenantID, spec.DefinitionID).Scan(&base); err != nil {
			return fmt.Errorf("workflow: read base version: %w", err)
		}
		crit := numbered(spec.Criteria, 0, actor.Name, false)
		critJSON, _ := json.Marshal(crit)
		ifaceJSON, _ := json.Marshal(iface)
		var ownerArg *string
		if owner != "" {
			ownerArg = &owner
		}
		var kindArg, hashArg *string
		if idem != nil {
			kindArg, hashArg = &kind, &hash
		}
		var id string
		err = tx.QueryRow(ctx,
			`INSERT INTO authoring_cases (tenant_id, definition_id, base_version, intent, criteria, interface, criteria_hash, opened_by, owner_instance, idem_key, idem_kind, idem_hash)
			 VALUES ($1, $2, $3, $4, $5::json, $6::json, $7, $8, $9, $10, $11, $12) RETURNING id::text`,
			tenantID, spec.DefinitionID, base, strings.TrimSpace(spec.Intent), string(critJSON), string(ifaceJSON),
			criteriaHash(crit, iface), actor.Name, ownerArg, idem, kindArg, hashArg).Scan(&id)
		if err != nil {
			return fmt.Errorf("workflow: open case: %w", err)
		}
		out, err = scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, id))
		return err
	})
	var pgErr *pgconn.PgError
	if spec.IdempotencyKey != "" && errors.As(err, &pgErr) && pgErr.Code == "23505" {
		// A concurrent open with the same key committed between the look and
		// the insert; the retry's answer is that case.
		prev, rerr := e.caseByKey(ctx, e.pool, tenantID, spec.IdempotencyKey, kind, hash)
		if errors.Is(rerr, ErrIdempotencyReuse) {
			return Case{}, rerr
		}
		if rerr != nil {
			return Case{}, err
		}
		return prev, nil
	}
	return out, err
}

// ErrIdempotencyReuse is a key that already names a different request: another
// kind of write, another body, or another case. Answering it with the first
// request's result would let a caller believe a write happened that did not.
var ErrIdempotencyReuse = fmt.Errorf("%w: this Idempotency-Key was used for another request", ErrState)

// idemPrint is what a key is bound to besides its case: the kind of write and
// a hash of what it carried. A retry carries the same; a reuse does not.
func idemPrint(kind string, v any) (k, h string) {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return kind, hex.EncodeToString(sum[:])
}

// claimWrite makes a retried write the same write. A call that ran before its
// result reached the caller runs again (the loop is at-least-once), and a
// criterion added twice or a scenario submitted twice is not what was meant.
// The key is claimed in the write's own transaction, so it exists exactly when
// the change does. A repeat answers with the case as it is now, even if a
// confirmation came in between: the answer to "did it happen" is yes.
func claimWrite(ctx context.Context, tx pgx.Tx, tenantID string, c Case, key, kind, hash string) (fresh bool, err error) {
	if key == "" {
		return true, nil
	}
	if len(key) > maxIdempotencyKey {
		return false, invalidf("the idempotency key is %d bytes, over the %d it may have", len(key), maxIdempotencyKey)
	}
	tag, err := tx.Exec(ctx, `INSERT INTO authoring_writes (tenant_id, idem_key, case_id, kind, body_hash) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, tenantID, key, c.ID, kind, hash)
	if err != nil {
		return false, fmt.Errorf("workflow: claim write key: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	var other string
	var oldKind, oldHash *string
	if err := tx.QueryRow(ctx, `SELECT case_id::text, kind, body_hash FROM authoring_writes WHERE tenant_id = $1 AND idem_key = $2`, tenantID, key).Scan(&other, &oldKind, &oldHash); err != nil {
		return false, fmt.Errorf("workflow: read write key: %w", err)
	}
	if other != c.ID || !sameRequest(oldKind, oldHash, kind, hash) {
		return false, ErrIdempotencyReuse
	}
	return false, nil
}

// caseByKey is the case a key opened, or ErrIdempotencyReuse when the key
// named another open. ErrNotFound when no case holds the key.
func (e *Engine) caseByKey(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tenantID, key, kind, hash string) (Case, error) {
	prev, err := scanCase(q.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE tenant_id = $1 AND idem_key = $2`, tenantID, key))
	if err != nil {
		return Case{}, err
	}
	var oldKind, oldHash *string
	if err := q.QueryRow(ctx, `SELECT idem_kind, idem_hash FROM authoring_cases WHERE id = $1`, prev.ID).Scan(&oldKind, &oldHash); err != nil {
		return Case{}, fmt.Errorf("workflow: read case key: %w", err)
	}
	if !sameRequest(oldKind, oldHash, kind, hash) {
		return Case{}, ErrIdempotencyReuse
	}
	return prev, nil
}

// sameRequest compares a stored fingerprint with a retry's. A row from before
// the fingerprints existed has none, and is matched by its case alone.
func sameRequest(oldKind, oldHash *string, kind, hash string) bool {
	return oldKind == nil || oldHash == nil || (*oldKind == kind && *oldHash == hash)
}

// ReviseCriteria replaces the criteria (and the interface) while no person
// has confirmed them. After that they only grow, through AddCriteria, so what
// was confirmed stays what it was.
func (e *Engine) ReviseCriteria(ctx context.Context, tenantID string, actor Actor, caseID string, criteria []string, iface *Interface, idemKey string) (Case, error) {
	if err := authorOrAdmin(actor, "revising criteria"); err != nil {
		return Case{}, err
	}
	if len(criteria) > maxCriteria {
		return Case{}, invalidf("%d criteria, over the %d allowed", len(criteria), maxCriteria)
	}
	if err := checkCriterionTexts(criteria); err != nil {
		return Case{}, err
	}
	var ni *Interface
	if iface != nil {
		n, err := normalizeInterface(*iface)
		if err != nil {
			return Case{}, err
		}
		ni = &n
	}
	var out Case
	kind, hash := idemPrint("revise", []any{criteria, ni})
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		c, err := lockCase(ctx, tx, tenantID, caseID)
		if err != nil {
			return err
		}
		if fresh, err := claimWrite(ctx, tx, tenantID, c, idemKey, kind, hash); err != nil || !fresh {
			if err != nil {
				return err
			}
			out = c
			return nil
		}
		if c.Status != CaseCriteria {
			return fmt.Errorf("%w: case %s is %s; criteria a person confirmed are not rewritten, add to them instead", ErrState, c.ID, c.Status)
		}
		c.Criteria = numbered(criteria, 0, actor.Name, false)
		// Nil keeps the interface the case has: a script that revises only the
		// wording must not erase the names the scenario writer relies on, and
		// the current one is read here, under the lock.
		if ni != nil {
			c.Interface = *ni
		}
		c.CriteriaHash = caseHash(c)
		ifaceJSON, _ := json.Marshal(c.Interface)
		if err := storeCriteria(ctx, tx, c); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE authoring_cases SET interface = $2::json WHERE id = $1`, c.ID, string(ifaceJSON)); err != nil {
			return err
		}
		out, err = scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, c.ID))
		return err
	})
	return out, err
}

// AddCriteria appends criteria. Before the confirmation they are part of what
// is confirmed; after it they are marked, so a reader of the proposal sees
// which criteria no person has looked at. Nothing is edited or removed.
func (e *Engine) AddCriteria(ctx context.Context, tenantID string, actor Actor, caseID string, criteria []string, idemKey string) (Case, error) {
	if err := authorOrAdmin(actor, "adding criteria"); err != nil {
		return Case{}, err
	}
	if len(criteria) == 0 {
		return Case{}, invalidf("no criteria to add")
	}
	if err := checkCriterionTexts(criteria); err != nil {
		return Case{}, err
	}
	var out Case
	kind, hash := idemPrint("add", criteria)
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		c, err := lockCase(ctx, tx, tenantID, caseID)
		if err != nil {
			return err
		}
		if fresh, err := claimWrite(ctx, tx, tenantID, c, idemKey, kind, hash); err != nil || !fresh {
			if err != nil {
				return err
			}
			out = c
			return nil
		}
		if c.Status == CaseClosed {
			return fmt.Errorf("%w: case %s is closed", ErrState, c.ID)
		}
		if len(c.Criteria)+len(criteria) > maxCriteria {
			return invalidf("%d criteria in all, over the %d allowed", len(c.Criteria)+len(criteria), maxCriteria)
		}
		c.Criteria = append(c.Criteria, numbered(criteria, len(c.Criteria), actor.Name, c.Status == CaseConfirmed)...)
		c.CriteriaHash = caseHash(c)
		if err := storeCriteria(ctx, tx, c); err != nil {
			return err
		}
		out, err = scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, c.ID))
		return err
	})
	return out, err
}

// ConfirmCriteria is a person freezing the criteria. It names the hash the
// person read; criteria that changed since are a conflict. The assistant that
// wrote the criteria cannot confirm them: not the case's opener, and not a
// holder of the author role, whatever else it holds.
//
// The instance that opened the case is woken in the same transaction, so a
// confirmation that committed is never one the workflow did not hear of.
func (e *Engine) ConfirmCriteria(ctx context.Context, tenantID string, actor Actor, caseID, hash string) (Case, error) {
	if err := requireRole(actor, "confirming criteria", PublisherRole); err != nil {
		return Case{}, err
	}
	if hasRole(actor, AuthorRole) {
		return Case{}, fmt.Errorf("%w: a principal that writes criteria does not confirm them", ErrForbidden)
	}
	var out Case
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		c, err := lockCase(ctx, tx, tenantID, caseID)
		if err != nil {
			return err
		}
		if actor.Name == c.OpenedBy {
			return fmt.Errorf("%w: %s opened this case; another person confirms its criteria", ErrForbidden, actor.Name)
		}
		if c.Status != CaseClosed && c.Origin == OriginDiagram {
			// The criteria and interface of a diagram case are what the edit
			// changed; whoever made or shaped that change does not also
			// confirm it. An admin is not stopped by the author rule, and may
			// follow up on a case it did not open.
			shaped := slices.ContainsFunc(c.Withdrawn, func(w WithdrawnScenario) bool { return w.By == actor.Name })
			if !shaped {
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM diagram_edits WHERE case_id = $1 AND by_name = $2)`, c.ID, actor.Name).Scan(&shaped); err != nil {
					return fmt.Errorf("workflow: read diagram editors: %w", err)
				}
			}
			if shaped {
				return fmt.Errorf("%w: %s edited this workflow in the diagram or withdrew scenarios of this case; another person confirms its criteria", ErrForbidden, actor.Name)
			}
		}
		switch {
		case c.Status == CaseClosed:
			return fmt.Errorf("%w: case %s is closed", ErrState, c.ID)
		case c.Status == CaseConfirmed && c.ConfirmedBy == actor.Name && c.CriteriaHash == hash:
			// A retry of a confirmation that went through: the same answer,
			// and no second signal.
			out = c
			return nil
		case c.Status == CaseConfirmed:
			return fmt.Errorf("%w: the criteria of case %s were confirmed by %s", ErrState, c.ID, c.ConfirmedBy)
		case len(c.Criteria) == 0:
			return invalidf("case %s has no criteria; there is nothing to confirm", c.ID)
		case hash != c.CriteriaHash:
			return ErrCriteriaChanged
		}
		if _, err := tx.Exec(ctx,
			`UPDATE authoring_cases SET status = 'confirmed', confirmed_by = $2, confirmed_at = now(), updated_at = now() WHERE id = $1`,
			c.ID, actor.Name); err != nil {
			return fmt.Errorf("workflow: confirm criteria: %w", err)
		}
		if err := e.tellOwner(ctx, tx, tenantID, c, actor); err != nil {
			return err
		}
		out, err = scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, c.ID))
		return err
	})
	return out, err
}

// tellOwner sends authoring.criteria to the instance that opened the case.
func (e *Engine) tellOwner(ctx context.Context, tx pgx.Tx, tenantID string, c Case, by Actor) error {
	payload, _ := json.Marshal(map[string]string{"case": c.ID, "hash": c.CriteriaHash})
	return e.signalOwner(ctx, tx, tenantID, c, SignalCriteria, payload, authoringKeyPrefix+c.ID+":criteria", by)
}

// signalOwner sends the engine's signal to the instance that opened the case,
// if it is still live and waits for that name. An instance that ended, or
// never declared the signal, is not an error: the state change is the fact,
// and the signal is only the way a waiting workflow learns of it.
func (e *Engine) signalOwner(ctx context.Context, tx pgx.Tx, tenantID string, c Case, name string, payload json.RawMessage, key string, by Actor) error {
	if c.OwnerInstance == "" {
		return nil
	}
	ag, err := lockAgent(ctx, tx, tenantID, c.OwnerInstance)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if ag.Kind != KindWorkflow || isEnded(ag.Status) {
		return nil
	}
	def, err := loadDefinition(ctx, tx, tenantID, ag.DefinitionID, ag.DefinitionVersion)
	if err != nil {
		return err
	}
	if !slices.Contains(def.Signals, name) {
		return nil
	}
	// The state change is the fact; the signal is only how a waiting workflow
	// hears of it. A refused delivery (a full buffer, a payload over the
	// limit, a key someone else holds) must not undo what a person decided, so
	// it runs in a savepoint and its failure is logged and left.
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if _, err := e.signalIn(ctx, sp, tenantID, SignalSpec{
		InstanceID: ag.ID, Name: name, Payload: payload, Source: SourceEngine, IdempotencyKey: key, By: by,
	}); err != nil {
		sp.Rollback(ctx) //nolint:errcheck // the delivery error is the one to report
		e.log.Warn("authoring: the owner was not told", "signal", name, "case", c.ID, "instance", ag.ID, "err", err)
		return nil
	}
	return sp.Commit(ctx)
}

const notConfirmedMsg = "criteria of case %s are not confirmed yet; code and scenarios come after a person confirmed them (Fachkonzept §17)"

// SubmitScenarios appends scenarios to a confirmed case, all or none. They are
// evidence for the criteria, so each must say what it expects, name criteria
// that exist, and run scripted against the case's own workflow: a scenario
// that read production (shadow, replay) or spent money (a real model) cannot
// be what a proposal is judged by.
//
// An assistant that can also write code does not write the scenarios: the
// second pair of eyes is the point, so a caller whose definition enables the
// author pack is refused here, whatever roles it holds.
func (e *Engine) SubmitScenarios(ctx context.Context, tenantID string, actor Actor, caseID string, scenarios []*scenario.Scenario, idemKey string) (Case, error) {
	if err := authorOrAdmin(actor, "submitting scenarios"); err != nil {
		return Case{}, err
	}
	if len(scenarios) == 0 {
		return Case{}, invalidf("no scenarios to submit")
	}
	var out Case
	kind, hash := idemPrint("scenarios", scenarios)
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		if err := refuseAuthoringAgent(ctx, tx, tenantID, actor); err != nil {
			return err
		}
		c, err := lockCase(ctx, tx, tenantID, caseID)
		if err != nil {
			return err
		}
		if fresh, err := claimWrite(ctx, tx, tenantID, c, idemKey, kind, hash); err != nil || !fresh {
			if err != nil {
				return err
			}
			out = c
			return nil
		}
		if c.Status != CaseConfirmed {
			return fmt.Errorf("%w: "+notConfirmedMsg, ErrState, c.ID)
		}
		if len(c.Scenarios)+len(scenarios) > maxCaseScenarios {
			return invalidf("%d scenarios in all, over the %d a case may hold", len(c.Scenarios)+len(scenarios), maxCaseScenarios)
		}
		names := map[string]bool{}
		for _, s := range c.Scenarios {
			names[s.Scenario.Name] = true
		}
		now := time.Now().UTC()
		var errs []error
		for i, sc := range scenarios {
			if sc == nil {
				errs = append(errs, invalidf("scenario %d is empty", i+1))
				continue
			}
			if err := checkCaseScenario(sc, c); err != nil {
				errs = append(errs, invalidf("scenario %q: %v", sc.Name, err))
				continue
			}
			if slices.ContainsFunc(c.Withdrawn, func(w WithdrawnScenario) bool { return w.Name == sc.Name }) {
				// Under the old name a re-added scenario would read, in the
				// review, as the carried one that was withdrawn.
				errs = append(errs, invalidf("scenario %q: a scenario of that name was withdrawn from this case; pick another name for a new one", sc.Name))
				continue
			}
			if names[sc.Name] {
				errs = append(errs, invalidf("scenario %q: a scenario of that name is in the case already; scenarios are only added, so pick another name", sc.Name))
				continue
			}
			names[sc.Name] = true
			c.Scenarios = append(c.Scenarios, CaseScenario{By: actor.Name, At: now, Scenario: sc})
		}
		if len(errs) > 0 {
			return errors.Join(errs...)
		}
		b, err := json.Marshal(c.Scenarios)
		if err != nil {
			return fmt.Errorf("workflow: store scenarios: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE authoring_cases SET scenarios = $2::json, updated_at = now() WHERE id = $1`, c.ID, string(b)); err != nil {
			return fmt.Errorf("workflow: store scenarios: %w", err)
		}
		out, err = scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, c.ID))
		return err
	})
	return out, err
}

// checkCaseScenario is what a scenario must be to count in a case.
func checkCaseScenario(sc *scenario.Scenario, c Case) error {
	if err := checkScenarioShape(sc, c.DefinitionID); err != nil {
		return err
	}
	for _, id := range sc.Criteria {
		if !slices.ContainsFunc(c.Criteria, func(k CaseCriterion) bool { return k.ID == id }) {
			return invalidf("it names criterion %s, which this case does not have (it has %s)", id, criterionIDs(c.Criteria))
		}
	}
	return nil
}

// checkScenarioShape is what a scenario must be wherever it is judged, with no
// case in sight: the pure half of checkCaseScenario, which a scenario writer's
// checkScenario() runs without touching the engine. workflowID is the
// definition the scenario must name; "" skips that one check.
func checkScenarioShape(sc *scenario.Scenario, workflowID string) error {
	// The specific refusals come before Validate, which would say the same
	// thing in more general words (or, for a real model, in words about a
	// feature that is not coming to this case).
	switch {
	case sc.Shadow != nil:
		return invalidf("a shadow scenario reads production; it is not evidence a proposal may rest on")
	case sc.Replay != nil:
		return invalidf("a replay scenario reads recorded production; it is not evidence a proposal may rest on")
	case sc.Case != nil:
		return invalidf("a scenario exported from production (case:) carries recorded production answers; it is not evidence a proposal may rest on")
	case sc.Probe != nil:
		return invalidf("a model probe spends money and measures a frequency, not a result; it is not evidence a proposal may rest on, and the check stays deterministic. Start it with the API or `workflow simulate --probe`")
	case sc.Model == scenario.ModelReal:
		return invalidf("a scenario with a real model spends money and is not repeatable; script the model")
	case workflowID != "" && sc.Workflow != workflowID:
		return invalidf("it must name workflow: %s, the definition of this case", workflowID)
	case sc.Expect == nil || !expectsSomething(sc.Expect):
		return invalidf("it has no expect that checks anything (status, stages, approvals, effects, calls, never, answer, agents or output): a scenario that expects nothing passes whatever the code does")
	}
	return sc.Validate()
}

// expectsSomething is the proposal check's rule (checksSomething) stated on
// the file: the gaps check every run gets does not count, so an expect that
// names none of these would pass for any draft. A non-nil empty list does
// count; it says "none".
func expectsSomething(e *scenario.Expect) bool {
	return e.Status != "" || e.WaitingFor != nil || e.Approvals != nil || e.Effects != nil || len(e.Calls) > 0 ||
		len(e.Never) > 0 || e.Answer != nil || e.Stages != nil || len(e.Agents) > 0 || len(e.Output) > 0
}

func criterionIDs(cs []CaseCriterion) string {
	ids := make([]string, len(cs))
	for i, c := range cs {
		ids[i] = c.ID
	}
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

// refuseAuthoringAgent refuses an agent caller whose definition enables the
// author pack. The role check alone would not: the assistant's role set is
// fixed by the host, and nothing else says which agent holds the pen.
func refuseAuthoringAgent(ctx context.Context, tx pgx.Tx, tenantID string, a Actor) error {
	return refuseAgentWithPack(ctx, tx, tenantID, a, "author", "can write code, so it does not write the scenarios that judge the code")
}

// refuseAgentWithPack refuses an agent caller whose definition enables pack.
func refuseAgentWithPack(ctx context.Context, tx pgx.Tx, tenantID string, a Actor, pack, why string) error {
	id, ok := strings.CutPrefix(a.Name, agentActorPrefix)
	if !ok {
		return nil
	}
	if notFoundIfNotUUID(id) != nil {
		return fmt.Errorf("%w: %s is not an agent of this tenant", ErrForbidden, a.Name)
	}
	var defID string
	var ver int
	err := tx.QueryRow(ctx, `SELECT definition_id, definition_version FROM agents WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&defID, &ver)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s is not an agent of this tenant", ErrForbidden, a.Name)
	}
	if err != nil {
		return fmt.Errorf("workflow: read caller: %w", err)
	}
	def, err := loadDefinition(ctx, tx, tenantID, defID, ver)
	if err != nil {
		return err
	}
	if slices.Contains(def.Packs, pack) {
		return fmt.Errorf("%w: %s %s", ErrForbidden, defID, why)
	}
	return nil
}

// Case reads one case. The author who works on it and the publisher who will
// confirm it may read it; a simulator alone may not. The tenant's other cases
// are not found, whoever asks.
func (e *Engine) Case(ctx context.Context, tenantID string, actor Actor, id string) (Case, error) {
	if err := requireRole(actor, "reading a case", AuthorRole, PublisherRole); err != nil {
		return Case{}, err
	}
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return Case{}, err
	}
	return scanCase(e.pool.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1 AND tenant_id = $2`, id, tenantID))
}

// Cases lists the tenant's cases, newest first. status filters when set.
func (e *Engine) Cases(ctx context.Context, tenantID string, actor Actor, status string) ([]Case, error) {
	if err := requireRole(actor, "listing cases", AuthorRole, PublisherRole); err != nil {
		return nil, err
	}
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT `+caseCols+` FROM authoring_cases WHERE tenant_id = $1 AND ($2 = '' OR status = $2)
		 ORDER BY created_at DESC, id LIMIT $3`, tenantID, status, maxPage)
	if err != nil {
		return nil, fmt.Errorf("workflow: list cases: %w", err)
	}
	defer rows.Close()
	out := []Case{}
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CloseCase ends a case. A publisher or an admin may close any; whoever
// opened it may close its own, since walking away from a case is not a
// decision about code.
func (e *Engine) CloseCase(ctx context.Context, tenantID string, actor Actor, id string) (Case, error) {
	// Before the lookup, so that who may not touch cases at all hears 403 and
	// not a 404 that would tell them which ids exist.
	if err := requireRole(actor, "closing a case", AuthorRole, PublisherRole); err != nil {
		return Case{}, err
	}
	var out Case
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		c, err := lockCase(ctx, tx, tenantID, id)
		if err != nil {
			return err
		}
		if !actor.Admin && !hasRole(actor, PublisherRole) && actor.Name != c.OpenedBy {
			return fmt.Errorf("%w: closing a case needs the role %s, or being the one who opened it", ErrForbidden, PublisherRole)
		}
		if c.Status != CaseClosed {
			if _, err := tx.Exec(ctx, `UPDATE authoring_cases SET status = 'closed', updated_at = now() WHERE id = $1`, c.ID); err != nil {
				return fmt.Errorf("workflow: close case: %w", err)
			}
		}
		out, err = scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, c.ID))
		return err
	})
	return out, err
}

// WithdrawScenarios takes carried scenarios out of a diagram case that is
// still collecting its criteria. A diagram edit can make a scenario of the
// version before it false on purpose (the threshold it pins is the thing that
// changed), and a carried scenario that can never pass would block the case
// for good; withdrawing it is the author's recorded choice, and the review
// lists it so a publisher sees what no longer judges the draft.
//
// Only before the confirmation, and only carried ones: the confirmation covers
// the scenarios that remain (the hash names them), so a scenario that left
// after a person confirmed would be a change to what they confirmed, and a
// scenario another person wrote for this case is theirs to remove.
func (e *Engine) WithdrawScenarios(ctx context.Context, tenantID string, actor Actor, caseID string, names []string) (Case, error) {
	if err := authorOrAdmin(actor, "withdrawing scenarios"); err != nil {
		return Case{}, err
	}
	if len(names) == 0 {
		return Case{}, invalidf("name the carried scenarios to withdraw")
	}
	var out Case
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		c, err := lockCase(ctx, tx, tenantID, caseID)
		if err != nil {
			return err
		}
		if c.Status != CaseCriteria {
			return fmt.Errorf("%w: case %s is %s; carried scenarios are withdrawn while the criteria are open, because the confirmation covers the scenarios that remain", ErrState, c.ID, c.Status)
		}
		drop := map[string]bool{}
		for _, n := range names {
			i := slices.IndexFunc(c.Scenarios, func(s CaseScenario) bool { return s.Scenario.Name == n })
			switch {
			case i >= 0 && !c.Scenarios[i].Carried:
				return invalidf("scenario %q was written for this case, not carried from an earlier one; only a carried scenario is withdrawn", n)
			case i >= 0:
				drop[n] = true
			case slices.ContainsFunc(c.Withdrawn, func(w WithdrawnScenario) bool { return w.Name == n }):
				// A retry of a withdrawal that went through.
			default:
				return invalidf("case %s has no carried scenario %q; it has: %s", c.ID, n, carriedNames(c))
			}
		}
		if len(drop) == 0 {
			out = c
			return nil
		}
		now := e.now()
		kept := make([]CaseScenario, 0, len(c.Scenarios))
		for _, s := range c.Scenarios {
			if drop[s.Scenario.Name] {
				c.Withdrawn = append(c.Withdrawn, WithdrawnScenario{Name: s.Scenario.Name, By: actor.Name, At: now})
				continue
			}
			kept = append(kept, s)
		}
		c.Scenarios = kept
		c.CriteriaHash = caseHash(c)
		scen, _ := json.Marshal(c.Scenarios)
		wd, _ := json.Marshal(c.Withdrawn)
		if _, err := tx.Exec(ctx,
			`UPDATE authoring_cases SET scenarios = $2::json, withdrawn = $3::json, criteria_hash = $4, updated_at = now() WHERE id = $1`,
			c.ID, string(scen), string(wd), c.CriteriaHash); err != nil {
			return fmt.Errorf("workflow: withdraw scenarios: %w", err)
		}
		out, err = scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1`, c.ID))
		return err
	})
	return out, err
}

func carriedNames(c Case) string {
	var n []string
	for _, s := range c.Scenarios {
		if s.Carried {
			n = append(n, s.Scenario.Name)
		}
	}
	if len(n) == 0 {
		return "none"
	}
	return strings.Join(n, ", ")
}

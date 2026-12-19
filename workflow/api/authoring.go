package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// idemHeader is how a client retries a write safely. It becomes the engine's
// own idempotency key, which is claimed in the write's transaction: a retry
// after a lost answer is the same write, not a second criterion.
const idemHeader = "Idempotency-Key"

// reservedKeyPrefix is the assistant's own: its calls are keyed "agent:seq:index"
// in-process, and a client that could send such a key over HTTP could collide
// with the assistant's retry of the same write.
const reservedKeyPrefix = "agent:"

// idemKey is the request's key, or false after answering 400 for one that
// starts with the reserved prefix.
func idemKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	k := r.Header.Get(idemHeader)
	if strings.HasPrefix(k, reservedKeyPrefix) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("an Idempotency-Key starting %q is reserved for the assistant's own calls", reservedKeyPrefix))
		return "", false
	}
	return k, true
}

// authoringRoutes is the whole of ADR-0034's HTTP face in one place. The
// guards mirror what the engine checks; the engine stays authoritative, since
// the assistant calls it in-process and never passes a route.
func (s *Server) authoringRoutes(mux *http.ServeMux) {
	author := s.roleGuard(false, workflow.AuthorRole)
	reader := s.roleGuard(false, workflow.AuthorRole, workflow.PublisherRole)
	// A principal that writes does not decide: the same rule as the engine's,
	// so a token holding both is refused before it reaches a handler.
	publisher := s.roleGuard(true, workflow.PublisherRole)
	mux.HandleFunc("POST /v1/authoring/cases", author(s.openCase))
	mux.HandleFunc("GET /v1/authoring/cases", reader(s.listCases))
	mux.HandleFunc("GET /v1/authoring/cases/{id}", reader(s.getCase))
	mux.HandleFunc("PUT /v1/authoring/cases/{id}/criteria", author(s.reviseCriteria))
	mux.HandleFunc("POST /v1/authoring/cases/{id}/criteria", author(s.addCriteria))
	mux.HandleFunc("POST /v1/authoring/cases/{id}/criteria/confirm", publisher(s.confirmCriteria))
	mux.HandleFunc("POST /v1/authoring/cases/{id}/scenarios", author(s.submitScenarios))
	mux.HandleFunc("POST /v1/authoring/cases/{id}/proposals", author(s.propose))
	mux.HandleFunc("GET /v1/authoring/cases/{id}/proposals", reader(s.listProposals))
	mux.HandleFunc("POST /v1/authoring/cases/{id}/close", reader(s.closeCase))
	mux.HandleFunc("GET /v1/proposals/{id}", reader(s.getProposal))
	mux.HandleFunc("POST /v1/proposals/{id}/publish", publisher(s.publishProposal))
	mux.HandleFunc("POST /v1/proposals/{id}/decline", publisher(s.declineProposal))
	s.editRoutes(mux, author, reader)
}

// roleGuard lets the tenant token and the named roles through. With noAuthor
// a principal that also holds the author role is refused: confirming and
// publishing are a person's, and the writer is not that person.
func (s *Server) roleGuard(noAuthor bool, roles ...string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			a := actorOf(r)
			if !a.Admin {
				if !slices.ContainsFunc(roles, func(role string) bool { return slices.Contains(a.Roles, role) }) {
					writeError(w, http.StatusForbidden, "this needs the tenant token or the role "+strings.Join(roles, " or "))
					return
				}
				if noAuthor && slices.Contains(a.Roles, workflow.AuthorRole) {
					writeError(w, http.StatusForbidden, "a principal that writes workflows does not decide on them")
					return
				}
			}
			next(w, r)
		}
	}
}

func (s *Server) openCase(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DefinitionID string             `json:"definition_id"`
		Intent       string             `json:"intent"`
		Criteria     []string           `json:"criteria"`
		Interface    workflow.Interface `json:"interface"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	key, ok := idemKey(w, r)
	if !ok {
		return
	}
	c, err := s.eng.OpenCase(r.Context(), tenantOf(r), actorOf(r), workflow.OpenCaseSpec{
		DefinitionID: req.DefinitionID, Intent: req.Intent, Criteria: req.Criteria, Interface: req.Interface,
		IdempotencyKey: key})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) listCases(w http.ResponseWriter, r *http.Request) {
	list, err := s.eng.Cases(r.Context(), tenantOf(r), actorOf(r), r.URL.Query().Get("status"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cases": list})
}

func (s *Server) getCase(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	c, err := s.eng.Case(r.Context(), tenantOf(r), actorOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) reviseCriteria(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		Criteria []string `json:"criteria"`
		// A pointer: a request that leaves the interface out keeps the one the
		// case has.
		Interface *workflow.Interface `json:"interface"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	key, ok := idemKey(w, r)
	if !ok {
		return
	}
	c, err := s.eng.ReviseCriteria(r.Context(), tenantOf(r), actorOf(r), id, req.Criteria, req.Interface, key)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) addCriteria(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		Criteria []string `json:"criteria"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	key, ok := idemKey(w, r)
	if !ok {
		return
	}
	c, err := s.eng.AddCriteria(r.Context(), tenantOf(r), actorOf(r), id, req.Criteria, key)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) confirmCriteria(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		Hash string `json:"hash"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	if req.Hash == "" {
		writeError(w, http.StatusBadRequest, "send the criteria_hash you read as hash")
		return
	}
	c, err := s.eng.ConfirmCriteria(r.Context(), tenantOf(r), actorOf(r), id, req.Hash)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// submitScenarios takes one scenario as YAML or a list as JSON objects, never
// both: what was meant by a body that has both is a guess.
func (s *Server) submitScenarios(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		Scenarios    []json.RawMessage `json:"scenarios"`
		ScenarioYAML string            `json:"scenario_yaml"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	key, ok := idemKey(w, r)
	if !ok {
		return
	}
	if (len(req.Scenarios) > 0) == (req.ScenarioYAML != "") {
		writeError(w, http.StatusBadRequest, "give exactly one of scenarios (a list of objects) and scenario_yaml (text)")
		return
	}
	var list []*scenario.Scenario
	srcs := req.Scenarios
	if req.ScenarioYAML != "" {
		srcs = []json.RawMessage{json.RawMessage(req.ScenarioYAML)}
	}
	for i, src := range srcs {
		sc, err := scenario.Parse(src)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("scenario %d: %v", i+1, err))
			return
		}
		list = append(list, sc)
	}
	c, err := s.eng.SubmitScenarios(r.Context(), tenantOf(r), actorOf(r), id, list, key)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) propose(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		Draft json.RawMessage `json:"draft"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	key, ok := idemKey(w, r)
	if !ok {
		return
	}
	p, err := s.eng.Propose(r.Context(), tenantOf(r), actorOf(r), id, req.Draft, key)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) closeCase(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	c, err := s.eng.CloseCase(r.Context(), tenantOf(r), actorOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// listProposals lists a case's proposals, newest revision first, so the
// browser editor can lead from a case to its Vorlage (ADR-0039).
func (s *Server) listProposals(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	// The case first: an id that is not the tenant's case is a 404, as on
	// every other case route, and not an empty list.
	if _, err := s.eng.Case(r.Context(), tenantOf(r), actorOf(r), id); err != nil {
		s.fail(w, err)
		return
	}
	list, err := s.eng.Proposals(r.Context(), tenantOf(r), actorOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if list == nil {
		list = []workflow.Proposal{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposals": list})
}

func (s *Server) getProposal(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	format := r.URL.Query().Get("format")
	if format != "" && format != "json" && format != "mermaid" {
		writeError(w, http.StatusBadRequest, `format must be "json" or "mermaid"`)
		return
	}
	rv, err := s.eng.Review(r.Context(), tenantOf(r), actorOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if format == "mermaid" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(rv.Mermaid))
		return
	}
	writeJSON(w, http.StatusOK, rv)
}

func (s *Server) publishProposal(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	p, err := s.eng.PublishProposal(r.Context(), tenantOf(r), actorOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) declineProposal(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	p, err := s.eng.DeclineProposal(r.Context(), tenantOf(r), actorOf(r), id, req.Reason)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

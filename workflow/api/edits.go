package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/diagram"
)

// editRoutes is ADR-0037's HTTP face. The guards are authoringRoutes' own: an
// edit is an author's write, the draft's diagram is read like the case.
func (s *Server) editRoutes(mux *http.ServeMux, author, reader func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("POST /v1/workflows/{id}/edits", author(s.startEdit))
	mux.HandleFunc("POST /v1/authoring/cases/{id}/edits", author(s.followEdit))
	mux.HandleFunc("POST /v1/authoring/cases/{id}/edits/propose", author(s.proposeEdit))
	mux.HandleFunc("POST /v1/authoring/cases/{id}/scenarios/withdraw", author(s.withdrawScenarios))
	mux.HandleFunc("GET /v1/authoring/cases/{id}/diagram", reader(s.caseDiagram))
}

// editWire is one edit as a client sends it. Written out here, not the
// engine's struct, so a field added there is not accepted on the wire until
// this file says so; unknown fields are refused by decode.
type editWire struct {
	Op       string          `json:"op"`
	Node     string          `json:"node"`
	Value    json.RawMessage `json:"value,omitempty"`
	Label    string          `json:"label,omitempty"`
	Position string          `json:"position,omitempty"`
	Role     string          `json:"role,omitempty"`
	TTL      string          `json:"ttl,omitempty"`
	DataFrom string          `json:"data_from,omitempty"`
	OnReject json.RawMessage `json:"on_reject,omitempty"`
}

func editsOf(in []editWire) []diagram.Edit {
	out := make([]diagram.Edit, len(in))
	for i, e := range in {
		out[i] = diagram.Edit{Op: e.Op, Node: e.Node, Value: e.Value, Label: e.Label, Position: e.Position,
			Role: e.Role, TTL: e.TTL, DataFrom: e.DataFrom, OnReject: e.OnReject}
	}
	return out
}

type editBody struct {
	BaseVersion int        `json:"base_version"`
	CodeHash    string     `json:"code_hash"`
	Edits       []editWire `json:"edits"`
}

// editRecordWire is a recorded edit. It leaves out the draft's code: the
// diagram next to it is what a reader of the answer needs.
type editRecordWire struct {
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
	CreatedAt    time.Time         `json:"created_at"`
}

type editAnswerWire struct {
	Case     workflow.Case      `json:"case"`
	Edit     editRecordWire     `json:"edit"`
	Diagram  diagram.Envelope   `json:"diagram"`
	Changes  diagram.Changes    `json:"changes"`
	Next     string             `json:"next"`
	Proposal *workflow.Proposal `json:"proposal,omitempty"`
}

// failEdit adds what only edits refuse: a typed refusal is the caller's input
// being unprocessable (422), with the node and the index so a client can point
// at the edit.
func (s *Server) failEdit(w http.ResponseWriter, err error) {
	var ee *diagram.EditError
	if errors.As(err, &ee) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": ee.Message, "code": ee.Code, "node": ee.Node, "index": ee.Index})
		return
	}
	// The engine's not-found text for an edit names what is missing (the
	// version, and the latest there is), which a bare "not found" would hide.
	// The names in it are the caller's own, in the caller's own tenant.
	if text, ok := strings.CutPrefix(err.Error(), workflow.ErrNotFound.Error()+": "); ok && errors.Is(err, workflow.ErrNotFound) {
		writeError(w, http.StatusNotFound, text)
		return
	}
	s.fail(w, err)
}

func (s *Server) startEdit(w http.ResponseWriter, r *http.Request) {
	s.edit(w, r, "", r.PathValue("id"))
}

func (s *Server) followEdit(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	s.edit(w, r, id, "")
}

func (s *Server) edit(w http.ResponseWriter, r *http.Request, caseID, definition string) {
	var req editBody
	if !decode(w, r, &req, false) {
		return
	}
	key, ok := idemKey(w, r)
	if !ok {
		return
	}
	res, err := s.eng.EditDiagram(r.Context(), tenantOf(r), actorOf(r), workflow.DiagramEditSpec{
		DefinitionID: definition, BaseVersion: req.BaseVersion, CodeHash: req.CodeHash, CaseID: caseID,
		Edits: editsOf(req.Edits), Via: workflow.ViaAPI, IdempotencyKey: key})
	if err != nil {
		s.failEdit(w, err)
		return
	}
	e := res.Edit
	writeJSON(w, http.StatusCreated, editAnswerWire{
		Case: res.Case, Diagram: res.Diagram, Changes: res.Changes, Next: res.Next, Proposal: res.Proposal,
		Edit: editRecordWire{ID: e.ID, CaseID: e.CaseID, Seq: e.Seq, By: e.By, Via: e.Via, BaseCodeHash: e.BaseCodeHash,
			CodeHash: e.CodeHash, Steps: e.Steps, Renamed: e.Renamed, Warnings: e.Warnings, CreatedAt: e.CreatedAt}})
}

func (s *Server) proposeEdit(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		CodeHash string `json:"code_hash"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	key, ok := idemKey(w, r)
	if !ok {
		return
	}
	p, err := s.eng.ProposeDiagramDraft(r.Context(), tenantOf(r), actorOf(r), id, req.CodeHash, key)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) withdrawScenarios(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		Names []string `json:"names"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	c, err := s.eng.WithdrawScenarios(r.Context(), tenantOf(r), actorOf(r), id, req.Names)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) caseDiagram(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	switch r.URL.Query().Get("format") {
	case "", "flowjson":
	case "blueprint":
		bp, err := s.eng.CaseBlueprint(r.Context(), tenantOf(r), actorOf(r), id)
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, bp)
		return
	default:
		writeError(w, http.StatusBadRequest, `format must be "flowjson" or "blueprint"; Mermaid text is on GET /v1/workflows/{id}/diagram?format=mermaid`)
		return
	}
	env, err := s.eng.CaseDiagram(r.Context(), tenantOf(r), actorOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, env)
}

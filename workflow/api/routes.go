package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow"
)

// The wire types are written out instead of marshalling the engine's structs:
// those have no json tags, and a rename of a Go field must not change what
// clients read.

type agentJSON struct {
	ID                string              `json:"id"`
	Definition        string              `json:"definition"`
	DefinitionVersion int                 `json:"definition_version"`
	Status            workflow.Status     `json:"status"`
	WaitingReason     string              `json:"waiting_reason,omitempty"`
	CorrelationKey    string              `json:"correlation_key,omitempty"`
	WakeAt            *time.Time          `json:"wake_at,omitempty"`
	Suspension        *sandbox.Suspension `json:"suspension,omitempty"`
	Failure           string              `json:"failure,omitempty"`
	Kind              string              `json:"kind"`
	ParentID          string              `json:"parent_id,omitempty"`
	Origin            string              `json:"origin,omitempty"`
	OriginRef         string              `json:"origin_ref,omitempty"`
	StartedBy         string              `json:"started_by,omitempty"`
	Stage             string              `json:"stage,omitempty"`
	Output            *string             `json:"output,omitempty"`
	Watched           bool                `json:"watched"`
	BudgetMicros      *int64              `json:"budget_micros,omitempty"`
	BudgetUsedMicros  int64               `json:"budget_used_micros"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
	ErasedAt          *time.Time          `json:"erased_at,omitempty"`
}

func agentOf(a workflow.Agent) agentJSON {
	return agentJSON{ID: a.ID, Definition: a.DefinitionID, DefinitionVersion: a.DefinitionVersion, Status: a.Status,
		WaitingReason: a.WaitingReason, CorrelationKey: a.CorrelationKey, WakeAt: a.WakeAt, Suspension: a.Suspension, Failure: a.Failure,
		Kind: a.Kind, ParentID: a.ParentID, Origin: a.Origin, OriginRef: a.OriginRef, StartedBy: a.StartedBy, Stage: a.Stage, Output: a.Output, Watched: a.Watched,
		BudgetMicros: a.BudgetMicros, BudgetUsedMicros: a.BudgetUsedMicros, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt, ErasedAt: a.ErasedAt}
}

type approvalJSON struct {
	ID               string          `json:"id"`
	AgentID          string          `json:"agent_id"`
	Func             string          `json:"func"`
	Class            string          `json:"class"`
	Role             string          `json:"role,omitempty"`
	Question         string          `json:"question"`
	Reason           string          `json:"reason,omitempty"`
	Targets          []string        `json:"targets"`
	Payload          json.RawMessage `json:"payload"`
	Script           string          `json:"script"`
	Editable         []string        `json:"editable,omitempty"`
	Confirm          []string        `json:"confirm,omitempty"`
	Edits            json.RawMessage `json:"edits,omitempty"`
	Status           string          `json:"status"`
	DecidedBy        string          `json:"decided_by,omitempty"`
	DecisionReason   string          `json:"decision_reason,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	ExpiresAt        time.Time       `json:"expires_at"`
	Roles            []string        `json:"roles,omitempty"`
	PostponableUntil *time.Time      `json:"postponable_until,omitempty"`
	DecidedAt        *time.Time      `json:"decided_at,omitempty"`
}

type stepJSON struct {
	Seq              int64           `json:"seq"`
	RunID            string          `json:"run_id"`
	Type             string          `json:"type"`
	Content          string          `json:"content"`
	ToolArgs         json.RawMessage `json:"tool_args,omitempty"`
	DurationMs       int32           `json:"duration_ms"`
	PromptTokens     int32           `json:"prompt_tokens"`
	CompletionTokens int32           `json:"completion_tokens"`
	CreatedAt        time.Time       `json:"created_at"`
}

func stepOf(s agentloop.RunStep) stepJSON {
	return stepJSON{Seq: s.Seq, RunID: s.RunID, Type: s.StepType, Content: s.Content, ToolArgs: s.ToolArgs,
		DurationMs: s.DurationMs, PromptTokens: s.PromptTokens, CompletionTokens: s.CompletionTokens, CreatedAt: s.CreatedAt}
}

func (s *Server) createAgent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Definition   string          `json:"definition"`
		Version      int             `json:"version"`
		Message      string          `json:"message"`
		Input        json.RawMessage `json:"input"`
		InitialState json.RawMessage `json:"initial_state"`
		// Key is the business key a workflow instance is signalled by.
		Key string `json:"key"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	// Which of message and input a definition takes is the engine's to say,
	// since it knows the definition's kind; only what is missing from both
	// is plain here.
	if req.Definition == "" || (req.Message == "" && len(req.Input) == 0) || req.Version < 0 {
		writeError(w, http.StatusBadRequest, "definition and a message (an agent) or an input (a workflow) are required")
		return
	}
	if len(req.Input) > 0 && !json.Valid(req.Input) {
		writeError(w, http.StatusBadRequest, "input must be JSON")
		return
	}
	if len(req.InitialState) > 0 && !json.Valid(req.InitialState) {
		writeError(w, http.StatusBadRequest, "initial_state must be JSON")
		return
	}
	a, err := s.eng.Start(r.Context(), tenantOf(r), workflow.StartSpec{
		Definition: req.Definition, Version: req.Version, Message: req.Message, Input: req.Input, InitialState: req.InitialState, Key: req.Key,
		// From the authenticated actor, never from the body: a client cannot name its own origin.
		StartedBy: actorOf(r).Name})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, agentOf(a))
}

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	var list []workflow.Agent
	var err error
	origin := r.URL.Query().Get("origin")
	if !workflow.ValidOrigin(origin) {
		writeError(w, http.StatusBadRequest, "origin is api, cron, webhook, child, mcp or unknown")
		return
	}
	if parent := r.URL.Query().Get("parent"); parent != "" {
		// The agents a workflow instance started: what its feed names by id.
		list, err = s.eng.Children(r.Context(), tenantOf(r), parent)
		if err == nil && r.URL.Query().Get("status") != "" {
			list = keepAgents(list, func(a workflow.Agent) bool { return string(a.Status) == r.URL.Query().Get("status") })
		}
		if err == nil && origin != "" {
			list = keepAgents(list, func(a workflow.Agent) bool {
				return a.Origin == origin || (origin == workflow.OriginUnknown && a.Origin == "")
			})
		}
	} else {
		list, err = s.eng.ListAgents(r.Context(), tenantOf(r), workflow.AgentFilter{Status: workflow.Status(r.URL.Query().Get("status")), Origin: origin})
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]agentJSON, len(list))
	for i, a := range list {
		out[i] = agentOf(a)
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": out})
}

func keepAgents(list []workflow.Agent, keep func(workflow.Agent) bool) []workflow.Agent {
	kept := list[:0]
	for _, a := range list {
		if keep(a) {
			kept = append(kept, a)
		}
	}
	return kept
}

func (s *Server) getAgent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	a, err := s.eng.Get(r.Context(), tenantOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, agentOf(a))
}

// control runs a state change and answers with the agent as it is after it.
func (s *Server) control(w http.ResponseWriter, r *http.Request, do func(tenant, id string) error) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	tenant := tenantOf(r)
	if err := do(tenant, id); err != nil {
		s.fail(w, err)
		return
	}
	a, err := s.eng.Get(r.Context(), tenant, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, agentOf(a))
}

func (s *Server) message(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message string `json:"message"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	if req.Message == "" {
		writeError(w, http.StatusBadRequest, "message is required")
		return
	}
	s.control(w, r, func(tenant, id string) error { return s.eng.Message(r.Context(), tenant, id, req.Message) })
}

func (s *Server) pause(w http.ResponseWriter, r *http.Request) {
	s.control(w, r, func(tenant, id string) error { return s.eng.Pause(r.Context(), tenant, id) })
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message string `json:"message"`
	}
	if !decode(w, r, &req, true) {
		return
	}
	s.control(w, r, func(tenant, id string) error { return s.eng.Resume(r.Context(), tenant, id, req.Message) })
}

func (s *Server) kill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hard bool `json:"hard"`
	}
	if !decode(w, r, &req, true) {
		return
	}
	s.control(w, r, func(tenant, id string) error { return s.eng.Kill(r.Context(), tenant, id, req.Hard) })
}

// input answers the ask() the agent is waiting on. The agent has at most one
// open question, so the body needs no input id; one may be given to make sure
// the answer is for the question the client saw.
func (s *Server) input(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		InputID string          `json:"input_id"`
		Value   json.RawMessage `json:"value"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	if len(req.Value) == 0 || !json.Valid(req.Value) {
		writeError(w, http.StatusBadRequest, "value is required and must be JSON")
		return
	}
	tenant := tenantOf(r)
	if _, err := s.eng.Get(r.Context(), tenant, id); err != nil {
		s.fail(w, err)
		return
	}
	pending, err := s.eng.Inputs(r.Context(), tenant, "pending")
	if err != nil {
		s.fail(w, err)
		return
	}
	inputID := ""
	for _, in := range pending {
		if in.AgentID == id && (req.InputID == "" || req.InputID == in.ID) {
			inputID = in.ID
		}
	}
	if inputID == "" {
		if req.InputID != "" {
			writeError(w, http.StatusNotFound, "not found")
		} else {
			writeError(w, http.StatusConflict, "the agent is not waiting for input")
		}
		return
	}
	if err := s.eng.Answer(r.Context(), tenant, inputID, req.Value, actorOf(r)); err != nil {
		s.fail(w, err)
		return
	}
	a, err := s.eng.Get(r.Context(), tenant, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, agentOf(a))
}

func (s *Server) steps(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	after, ok1 := queryInt(r, "after")
	limit, ok2 := queryInt(r, "limit")
	if !ok1 || !ok2 {
		writeError(w, http.StatusBadRequest, "after and limit must be non-negative integers")
		return
	}
	steps, err := s.eng.Steps(r.Context(), tenantOf(r), id, after, int(limit))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]stepJSON, len(steps))
	for i, st := range steps {
		out[i] = stepOf(st)
	}
	writeJSON(w, http.StatusOK, map[string]any{"steps": out})
}

func (s *Server) listApprovals(w http.ResponseWriter, r *http.Request) {
	list, err := s.eng.Approvals(r.Context(), tenantOf(r), r.URL.Query().Get("status"))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]approvalJSON, len(list))
	for i, a := range list {
		out[i] = approvalJSON{ID: a.ID, AgentID: a.AgentID, Func: a.Func, Class: a.Class, Role: a.Role, Question: a.Question, Reason: a.Reason,
			Targets: a.Targets, Payload: a.Payload, Editable: a.Editable, Confirm: a.Confirm, Edits: a.Edits, Script: a.Script, Status: a.Status, DecidedBy: a.DecidedBy,
			DecisionReason: a.DecisionReason, CreatedAt: a.CreatedAt, ExpiresAt: a.ExpiresAt, DecidedAt: a.DecidedAt,
			Roles: a.Roles, PostponableUntil: a.PostponableUntil}
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": out})
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var req struct {
		Approve *bool                      `json:"approve"`
		Reason  string                     `json:"reason"`
		Edits   map[string]json.RawMessage `json:"edits"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	if req.Approve == nil {
		writeError(w, http.StatusBadRequest, "approve (true or false) is required")
		return
	}
	err := s.eng.Decide(r.Context(), tenantOf(r), id, workflow.Decision{
		Approve: *req.Approve, Reason: req.Reason, Edits: req.Edits, Actor: actorOf(r)})
	if err != nil {
		s.fail(w, err)
		return
	}
	status := "denied"
	if *req.Approve {
		status = "approved"
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "status": status})
}

// definitionJSON is a definition as a client reads it back.
type definitionJSON struct {
	ID                string             `json:"id"`
	Version           int                `json:"version"`
	Kind              string             `json:"kind"`
	Description       string             `json:"description,omitempty"`
	Model             string             `json:"model,omitempty"`
	SystemPrompt      string             `json:"system_prompt,omitempty"`
	Packs             []string           `json:"packs"`
	AllowIrreversible []string           `json:"allow_irreversible"`
	Limits            workflow.Limits    `json:"limits"`
	Pricing           json.RawMessage    `json:"pricing,omitempty"`
	Code              string             `json:"code,omitempty"`
	Language          string             `json:"language,omitempty"`
	CodeHash          string             `json:"code_hash,omitempty"`
	Agents            map[string]int     `json:"agents,omitempty"`
	CreatedAt         time.Time          `json:"created_at"`
	WatchCount        int                `json:"watch_count"`
	WatchCompleted    int                `json:"watch_completed"`
	WatchEndedAt      *time.Time         `json:"watch_ended_at,omitempty"`
	RetiredAt         *time.Time         `json:"retired_at,omitempty"`
	Triggers          *workflow.Triggers `json:"triggers,omitempty"`
}

func (s *Server) getDefinition(w http.ResponseWriter, r *http.Request) {
	version := 0
	if v := r.PathValue("version"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		version = n
	}
	d, err := s.eng.GetDefinition(r.Context(), tenantOf(r), r.PathValue("id"), version)
	if err != nil {
		s.fail(w, err)
		return
	}
	packs, irreversible := d.Packs, d.AllowIrreversible
	if packs == nil {
		packs = []string{}
	}
	if irreversible == nil {
		irreversible = []string{}
	}
	writeJSON(w, http.StatusOK, definitionJSON{ID: d.ID, Version: d.Version, Kind: d.Kind, Description: d.Description, Model: d.Model,
		SystemPrompt: d.SystemPrompt, Packs: packs, AllowIrreversible: irreversible, Limits: d.Limits, Pricing: d.Pricing,
		Code: d.Code, Language: d.Language, CodeHash: d.CodeHash, Agents: d.Agents, CreatedAt: d.CreatedAt,
		WatchCount: d.WatchCount, WatchCompleted: d.WatchCompleted, WatchEndedAt: d.WatchEndedAt, RetiredAt: d.RetiredAt, Triggers: triggersOut(d.Triggers)})
}

func triggersOut(t workflow.Triggers) *workflow.Triggers {
	if len(t.Cron) == 0 && t.Webhook == nil {
		return nil
	}
	return &t
}

// getTriggers is what a definition's schedules are doing: when each fires
// next and what the last slots came to.
func (s *Server) getTriggers(w http.ResponseWriter, r *http.Request) {
	ts, err := s.eng.Triggers(r.Context(), tenantOf(r), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cron": ts})
}

func (s *Server) putDefinition(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind              string            `json:"kind"`
		Description       string            `json:"description"`
		Code              string            `json:"code"`
		Language          string            `json:"language"`
		Agents            []string          `json:"agents"`
		Model             string            `json:"model"`
		SystemPrompt      string            `json:"system_prompt"`
		Packs             []string          `json:"packs"`
		AllowIrreversible []string          `json:"allow_irreversible"`
		Limits            workflow.Limits   `json:"limits"`
		Pricing           json.RawMessage   `json:"pricing"`
		WatchCount        int               `json:"watch_count"`
		OutputSchema      json.RawMessage   `json:"output_schema"`
		Triggers          workflow.Triggers `json:"triggers"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "a definition needs an id")
		return
	}
	agents, err := workflow.ParseAgentRefs(req.Agents)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Pricing) > 0 && !json.Valid(req.Pricing) {
		writeError(w, http.StatusBadRequest, "pricing must be JSON")
		return
	}
	d, err := s.eng.PutDefinition(r.Context(), tenantOf(r), workflow.Definition{
		ID: id, Kind: req.Kind, Description: req.Description, Code: req.Code, Language: req.Language, Agents: agents,
		Model: req.Model, SystemPrompt: req.SystemPrompt, Packs: req.Packs,
		AllowIrreversible: req.AllowIrreversible, Limits: req.Limits, Pricing: req.Pricing, WatchCount: req.WatchCount, OutputSchema: req.OutputSchema, Triggers: req.Triggers})
	if err != nil {
		s.fail(w, err)
		return
	}
	out := map[string]any{"id": d.ID, "version": d.Version, "created_at": d.CreatedAt}
	if d.Kind == workflow.KindWorkflow {
		out["code_hash"] = d.CodeHash
		out["agents"] = d.Agents
	}
	writeJSON(w, http.StatusCreated, out)
}

// versionOf is the version number of the route, or false after answering 404.
func versionOf(w http.ResponseWriter, r *http.Request) (int, bool) {
	n, err := strconv.Atoi(r.PathValue("version"))
	if err != nil || n < 1 {
		writeError(w, http.StatusNotFound, "not found")
		return 0, false
	}
	return n, true
}

// killVersion stops every running instance of one version and retires it. It
// is admin like the other kills: it ends work the whole tenant depends on.
func (s *Server) killVersion(w http.ResponseWriter, r *http.Request) {
	version, ok := versionOf(w, r)
	if !ok {
		return
	}
	hard, err := strconv.ParseBool(r.URL.Query().Get("hard"))
	if r.URL.Query().Get("hard") != "" && err != nil {
		writeError(w, http.StatusBadRequest, "hard must be true or false")
		return
	}
	n, err := s.eng.KillVersion(r.Context(), tenantOf(r), r.PathValue("id"), version, hard)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"killed": n})
}

func (s *Server) unwatch(w http.ResponseWriter, r *http.Request) {
	version, ok := versionOf(w, r)
	if !ok {
		return
	}
	if err := s.eng.Unwatch(r.Context(), tenantOf(r), r.PathValue("id"), version); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type webhookJSON struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Events    []string  `json:"events"`
	CreatedAt time.Time `json:"created_at"`
	// Secret is set only in the response to creating the webhook.
	Secret string `json:"secret,omitempty"`
}

func webhookOf(w workflow.Webhook) webhookJSON {
	return webhookJSON{ID: w.ID, URL: w.URL, Events: w.Events, CreatedAt: w.CreatedAt}
}

func (s *Server) createWebhook(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL    string   `json:"url"`
		Events []string `json:"events"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	if req.URL == "" {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}
	hook, secret, err := s.eng.CreateWebhook(r.Context(), tenantOf(r), req.URL, req.Events)
	if err != nil {
		// What CreateWebhook refuses is the caller's input, and says how to
		// fix it; anything else is ours.
		if errors.Is(err, workflow.ErrInvalidWebhook) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.fail(w, err)
		return
	}
	out := webhookOf(hook)
	out.Secret = secret
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	list, err := s.eng.Webhooks(r.Context(), tenantOf(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]webhookJSON, len(list))
	for i, h := range list {
		out[i] = webhookOf(h)
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhooks": out})
}

func (s *Server) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.DeleteWebhook(r.Context(), tenantOf(r), r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

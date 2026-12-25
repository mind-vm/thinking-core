package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// CallResult is one stored call's function and what it returned.
type CallResult struct {
	Name   string
	Result json.RawMessage
}

// CallResults returns the newest stored results, up to limit, of the named
// functions in a session. Forgotten records count: Forget only says the replay
// cache is no longer needed, while the text was read all the same. Errors and
// Seq 0 are left out, as there is nothing a third party wrote in them.
//
// Sensitive calls never stored a result, so they cannot appear: their text is
// invisible here by design.
func (s *Store) CallResults(ctx context.Context, session string, names []string, limit int) ([]CallResult, error) {
	if len(names) == 0 {
		return []CallResult{}, nil
	}
	rows, err := s.q.Query(ctx,
		`SELECT name, result::text FROM pack_calls
		 WHERE session_id = $1 AND name = ANY($2) AND script_seq > 0 AND err = ''
		 ORDER BY created_at DESC, script_seq DESC, call_index DESC LIMIT $3`,
		session, names, limit)
	if err != nil {
		return nil, fmt.Errorf("pgstore: call results of %s: %w", session, err)
	}
	defer rows.Close()
	out := []CallResult{}
	for rows.Next() {
		var r CallResult
		var raw string
		if err := rows.Scan(&r.Name, &raw); err != nil {
			return nil, fmt.Errorf("pgstore: scan call result: %w", err)
		}
		r.Result = json.RawMessage(raw)
		out = append(out, r)
	}
	return out, rows.Err()
}

// HumanTexts returns what a person wrote into a session: its user messages and
// the answers that ended a wait (ask(), an approver's reason). The taint
// check trusts an address only if one of these has it. Oldest first: a
// session's first step is its first user message, which the check must be able
// to tell from the rest (see taintVerdict).
func (s *Store) HumanTexts(ctx context.Context, session string) ([]string, error) {
	rows, err := s.q.Query(ctx,
		`SELECT content FROM steps WHERE session_id = $1 AND step_type IN ('user', 'resume') ORDER BY seq`, session)
	if err != nil {
		return nil, fmt.Errorf("pgstore: human texts of %s: %w", session, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, fmt.Errorf("pgstore: scan text: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ReviewEdit is one field a person changed in a review(): what they were shown
// and what they made of it, both redacted. With Confirmed it is instead a field
// the review asked them to confirm, changed or not: Edited is what they said
// yes to.
type ReviewEdit struct {
	Shown, Edited json.RawMessage
	Confirmed     bool
}

// ReviewEdits returns the fields people changed or confirmed in a session's approved
// reviews.
func (s *Store) ReviewEdits(ctx context.Context, session string) ([]ReviewEdit, error) {
	rows, err := s.q.Query(ctx,
		`SELECT coalesce((payload->'args'->e.key)::text, 'null'), e.value::text, false
		 FROM approvals, json_each(edits) e WHERE agent_id = $1 AND status = 'approved' AND edits IS NOT NULL
		 UNION ALL
		 SELECT coalesce((payload->'args'->f.name)::text, 'null'), coalesce(edits->f.name, payload->'args'->f.name, 'null'::json)::text, true
		 FROM approvals, json_array_elements_text(coalesce(payload->'confirm', '[]'::json)) f(name)
		 WHERE agent_id = $1 AND status = 'approved' AND editable IS NOT NULL`, session)
	if err != nil {
		return nil, fmt.Errorf("pgstore: review edits of %s: %w", session, err)
	}
	defer rows.Close()
	out := []ReviewEdit{}
	for rows.Next() {
		var shown, edited string
		var confirmed bool
		if err := rows.Scan(&shown, &edited, &confirmed); err != nil {
			return nil, fmt.Errorf("pgstore: scan review edit: %w", err)
		}
		out = append(out, ReviewEdit{Shown: json.RawMessage(shown), Edited: json.RawMessage(edited), Confirmed: confirmed})
	}
	return out, rows.Err()
}

// ForeignInputs returns what a third party started the session with, as the
// JSON documents they sent (none for an instance a person started). The taint
// check treats their text as foreign: it is held apart from the first
// message, which would otherwise count as a person's words.
func (s *Store) ForeignInputs(ctx context.Context, session string) ([]string, error) {
	var raw *string
	err := s.q.QueryRow(ctx, `SELECT foreign_input::text FROM agents WHERE id = $1`, session).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pgstore: foreign input of %s: %w", session, err)
	}
	if raw == nil {
		return []string{}, nil
	}
	return []string{*raw}, nil
}

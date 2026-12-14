package workflow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrForbidden is returned when the caller is known and the tenant's own, but
// the roles it holds do not cover what it tried. It differs from ErrNotFound
// on purpose: a principal may know an approval exists (it lists them), and a
// 404 for something it can see would only mislead.
var ErrForbidden = errors.New("workflow: forbidden")

// Actor is who does something: the name recorded for it and what it may do.
type Actor struct {
	// Name is what decided_by and answered_by record.
	Name string
	// Roles are the roles a principal holds. They are ignored for an admin.
	Roles []string
	// Admin is the tenant's own token (and the engine itself, for an expiry):
	// it may decide anything, whatever the approver rules say.
	Admin bool
}

// MCPContentsRole and MCPOpsRole gate the MCP server's tiers that read what
// production holds and that steer instances. The names are dotted so they are
// unlikely to collide with a tenant's approver role, and they are reserved so
// the catalog never offers them as one. The HTTP API does not honour them.
const (
	MCPContentsRole = "mcp.contents"
	MCPOpsRole      = "mcp.ops"
)

// defaultApproverRole is who may decide a call no approver rule names.
const defaultApproverRole = "approver"

// Principal is a person or system with its own token under a tenant.
type Principal struct {
	ID       string
	TenantID string
	Name     string
	Roles    []string
}

// CreatePrincipal makes a principal and returns its token, which is not
// stored and cannot be shown again.
func (e *Engine) CreatePrincipal(ctx context.Context, tenantID, name string, roles []string) (Principal, string, error) {
	if name == "" {
		return Principal{}, "", errors.New("workflow: a principal needs a name")
	}
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return Principal{}, "", err
	}
	if strings.HasPrefix(name, agentActorPrefix) {
		return Principal{}, "", fmt.Errorf("workflow: a principal's name may not start with %q: that names an agent in the record", agentActorPrefix)
	}
	if err := checkRoleCombination(roles); err != nil {
		return Principal{}, "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Principal{}, "", fmt.Errorf("workflow: token: %w", err)
	}
	token := hex.EncodeToString(raw[:])
	hash := sha256.Sum256([]byte(token))
	roles = slices.Clone(roles)
	if roles == nil {
		roles = []string{}
	}
	p := Principal{TenantID: tenantID, Name: name, Roles: roles}
	err := e.pool.QueryRow(ctx,
		`INSERT INTO principals (tenant_id, name, token_hash, roles) VALUES ($1, $2, $3, $4) RETURNING id::text`,
		tenantID, name, hash[:], roles).Scan(&p.ID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "principals_tenant_id_name_key" {
		return Principal{}, "", fmt.Errorf("principal %s already exists in this tenant", name)
	}
	if err != nil {
		return Principal{}, "", fmt.Errorf("workflow: create principal: %w", err)
	}
	return p, token, nil
}

// RevokePrincipal ends a principal's access. Its token is refused from the
// next request on; the name stays taken so the record keeps meaning one person.
func (e *Engine) RevokePrincipal(ctx context.Context, tenantID, name string) error {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return err
	}
	tag, err := e.pool.Exec(ctx,
		`UPDATE principals SET revoked_at = now() WHERE tenant_id = $1 AND name = $2 AND revoked_at IS NULL`, tenantID, name)
	if err != nil {
		return fmt.Errorf("workflow: revoke principal: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Authenticate resolves a bearer token to its tenant and actor: the tenant's
// own token is the admin (with no name; the caller adds whatever it knows
// about who at the tenant acts), a principal's token its name and roles. An
// unknown or revoked token is ErrNotFound. It lives in the engine so the API
// and any other front door resolve a token by the same rule, and revocation
// takes effect on the next call whoever asks.
//
// The lookup is by the token's SHA-256, which is what the tenants and
// principals tables store. That makes the comparison an index lookup on a
// hash of a 256-bit random token: how long it takes says nothing about how
// close a guess was.
func (e *Engine) Authenticate(ctx context.Context, token string) (string, Actor, error) {
	sum := sha256.Sum256([]byte(token))
	hash := sum[:]
	var tenant string
	err := e.pool.QueryRow(ctx, `SELECT id::text FROM tenants WHERE token_hash = $1`, hash).Scan(&tenant)
	if err == nil {
		return tenant, Actor{Admin: true}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", Actor{}, err
	}
	var name string
	var roles []string
	err = e.pool.QueryRow(ctx,
		`SELECT tenant_id::text, name, roles FROM principals WHERE token_hash = $1 AND revoked_at IS NULL`, hash).Scan(&tenant, &name, &roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", Actor{}, ErrNotFound
	}
	if err != nil {
		return "", Actor{}, err
	}
	return tenant, Actor{Name: name, Roles: roles}, nil
}

// mayDecide reports whether the actor holds one of the roles.
func (a Actor) mayDecide(roles []string) bool {
	return a.Admin || slices.ContainsFunc(a.Roles, func(r string) bool { return slices.Contains(roles, r) })
}

// checkRoleCombination refuses the roles that must not meet on one token. The
// author writes and proposes; whoever can publish, or read what production
// did, must not also be the one whose proposal is judged. A tenant that wants
// one person to do both holds two principals, and the record says which one
// acted. Replays read production data, so the writer of code stays away from
// them for the same reason it stays away from shadow runs (ADR-0034).
func checkRoleCombination(roles []string) error {
	if !slices.Contains(roles, AuthorRole) {
		return nil
	}
	for _, other := range []string{PublisherRole, ShadowRole, ReplayRole} {
		if slices.Contains(roles, other) {
			return invalidf("a principal cannot hold %s and %s: what one writes the other must judge", AuthorRole, other)
		}
	}
	// The MCP tiers that read production contents or steer instances: the
	// token that writes code must not also read or move what that code runs on.
	for _, other := range []string{MCPContentsRole, MCPOpsRole} {
		if slices.Contains(roles, other) {
			return invalidf("a principal cannot hold %s and %s: the token that writes code must not read or steer production", AuthorRole, other)
		}
	}
	return nil
}

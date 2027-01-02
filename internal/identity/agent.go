package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Agent state lives only in site.db, outside the document store and its
// generation counter. Only the hash and a short prefix of the bearer persist.
const agentSchema = `
CREATE TABLE IF NOT EXISTS agent_credentials (
	id TEXT PRIMARY KEY,
	sub TEXT NOT NULL CHECK(trim(sub) <> ''),
	auth_kind TEXT NOT NULL,
	prefix TEXT NOT NULL DEFAULT '',
	secret_hash TEXT UNIQUE,
	key_id TEXT UNIQUE,
	public_jwk TEXT,
	roles TEXT NOT NULL DEFAULT '[]',
	resources TEXT NOT NULL DEFAULT '[]',
	methods TEXT NOT NULL DEFAULT '[]',
	sponsor TEXT NOT NULL DEFAULT '',
	delegated_by TEXT NOT NULL DEFAULT '',
	parent_cred_id TEXT NOT NULL DEFAULT '',
	depth_remaining INTEGER NOT NULL DEFAULT 0,
	max_active_children INTEGER NOT NULL DEFAULT 0,
	max_invites_hour INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','revoked')),
	label TEXT NOT NULL DEFAULT '',
	created_ms INTEGER NOT NULL,
	expires_ms INTEGER NOT NULL DEFAULT 0,
	revoked_ms INTEGER NOT NULL DEFAULT 0,
	last_used_ms INTEGER NOT NULL DEFAULT 0,
	CHECK ((auth_kind = 'bearer' AND secret_hash IS NOT NULL AND key_id IS NULL)
	    OR (auth_kind <> 'bearer' AND secret_hash IS NULL AND key_id IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS agent_credentials_sub ON agent_credentials(sub);
CREATE INDEX IF NOT EXISTS agent_credentials_parent ON agent_credentials(parent_cred_id);
CREATE INDEX IF NOT EXISTS agent_credentials_expires ON agent_credentials(expires_ms);
`

// CredentialOptions describes an operator-issued credential. A zero TTL
// means no expiry. Roles are the entire grant, independent of local accounts.
type CredentialOptions struct {
	Sub                                               string
	Roles, Resources, Methods                         []string
	Sponsor, DelegatedBy, ParentCredID                string
	DepthRemaining, MaxActiveChildren, MaxInvitesHour int
	Label                                             string
	TTL                                               time.Duration
}

// Credential is safe to list. Neither the token nor its hash is included.
type Credential struct {
	ID, Sub, AuthKind, Prefix                         string
	Roles, Resources, Methods                         []string
	Sponsor, DelegatedBy, ParentCredID                string
	DepthRemaining, MaxActiveChildren, MaxInvitesHour int
	Status, Label                                     string
	CreatedMS, ExpiresMS, RevokedMS, LastUsedMS       int64
}

func tokenHash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func stringArray(v []string) string {
	if len(v) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

var agentSubject = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// agentTables reports whether this site has agent tables, and makes them
// first when create is set. A site has them from its first credential and not before: most sites never use agent sign-in, and a managed
// host cannot. Whatever only reads or ends agent state finds nothing on a
// site without them, and makes nothing there.
func (u *Users) agentTables(ctx context.Context, create bool) (bool, error) {
	if err := u.schema(); err != nil {
		return false, err
	}
	if u.agents.Load() {
		return true, nil
	}
	if create {
		if _, err := u.DB.ExecContext(ctx, agentSchema); err != nil {
			return false, err
		}
		u.agents.Store(true)
		return true, nil
	}
	// Asked each time while there are none: the command line makes them in
	// another process. The last table of the schema stands for all of it.
	var one int
	err := u.DB.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type='table' AND name='agent_credentials'`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	u.agents.Store(true)
	return true, nil
}

// AgentsInUse reports whether the site holds an agent credential. Ended
// credentials still count until the janitor removes them.
func (u *Users) AgentsInUse(ctx context.Context) bool {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok {
		return false
	}
	var one int
	return u.DB.QueryRowContext(ctx, `SELECT 1 FROM agent_credentials LIMIT 1`).Scan(&one) == nil
}

// CreateBearerCredential returns the plaintext exactly once, on success.
func (u *Users) CreateBearerCredential(ctx context.Context, o CredentialOptions) (string, *Credential, error) {
	if _, err := u.agentTables(ctx, true); err != nil {
		return "", nil, err
	}
	return mintBearer(ctx, u.DB, o, time.Now())
}

type agentDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func agentToken(prefix string) string {
	var raw [32]byte
	rand.Read(raw[:])
	return prefix + base64.RawURLEncoding.EncodeToString(raw[:])
}

func mintBearer(ctx context.Context, db agentDB, o CredentialOptions, now time.Time) (string, *Credential, error) {
	if !agentSubject.MatchString(o.Sub) || strings.EqualFold(o.Sub, "users") || strings.EqualFold(o.Sub, "authenticated") {
		return "", nil, errors.New("identity: invalid agent subject")
	}
	if o.TTL < 0 || o.DepthRemaining < 0 || o.MaxActiveChildren < 0 || o.MaxInvitesHour < 0 {
		return "", nil, errors.New("identity: negative credential lifetime or limit")
	}
	token := agentToken("agt_")
	c := &Credential{
		ID: randHex(16), Sub: o.Sub, AuthKind: "bearer", Prefix: token[:12],
		Roles: o.Roles, Resources: o.Resources, Methods: o.Methods,
		Sponsor: o.Sponsor, DelegatedBy: o.DelegatedBy, ParentCredID: o.ParentCredID,
		DepthRemaining: o.DepthRemaining, MaxActiveChildren: o.MaxActiveChildren, MaxInvitesHour: o.MaxInvitesHour,
		Status: "active", Label: strings.TrimSpace(o.Label), CreatedMS: now.UnixMilli(),
	}
	if o.TTL > 0 {
		c.ExpiresMS = now.Add(o.TTL).UnixMilli()
	}
	_, err := db.ExecContext(ctx, `INSERT INTO agent_credentials
		(id, sub, auth_kind, prefix, secret_hash, roles, resources, methods, sponsor, delegated_by,
		 parent_cred_id, depth_remaining, max_active_children, max_invites_hour, label, created_ms, expires_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.Sub, c.AuthKind, c.Prefix, tokenHash(token), stringArray(c.Roles), stringArray(c.Resources),
		stringArray(c.Methods), c.Sponsor, c.DelegatedBy, c.ParentCredID, c.DepthRemaining,
		c.MaxActiveChildren, c.MaxInvitesHour, c.Label, c.CreatedMS, c.ExpiresMS)
	if err != nil {
		return "", nil, err
	}
	return token, c, nil
}

const credentialColumns = `id, sub, auth_kind, prefix, roles, resources, methods, sponsor, delegated_by,
	parent_cred_id, depth_remaining, max_active_children, max_invites_hour, status, label,
	created_ms, expires_ms, revoked_ms, last_used_ms`

func scanCredential(row interface{ Scan(...any) error }, extra ...any) (*Credential, error) {
	var c Credential
	var roles, resources, methods string
	fields := []any{&c.ID, &c.Sub, &c.AuthKind, &c.Prefix, &roles, &resources, &methods, &c.Sponsor,
		&c.DelegatedBy, &c.ParentCredID, &c.DepthRemaining, &c.MaxActiveChildren, &c.MaxInvitesHour,
		&c.Status, &c.Label, &c.CreatedMS, &c.ExpiresMS, &c.RevokedMS, &c.LastUsedMS}
	if err := row.Scan(append(fields, extra...)...); err != nil {
		return nil, err
	}
	if json.Unmarshal([]byte(roles), &c.Roles) != nil || c.Roles == nil ||
		json.Unmarshal([]byte(resources), &c.Resources) != nil || c.Resources == nil ||
		json.Unmarshal([]byte(methods), &c.Methods) != nil || c.Methods == nil {
		return nil, errors.New("identity: invalid credential scope")
	}
	return &c, nil
}

func (u *Users) ListCredentials(ctx context.Context) ([]Credential, error) {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok {
		return nil, err
	}
	q := `SELECT ` + credentialColumns + ` FROM agent_credentials`
	rows, err := u.DB.QueryContext(ctx, q+" ORDER BY created_ms, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Credential
	for rows.Next() {
		c, err := scanCredential(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (u *Users) GetCredential(ctx context.Context, id string) (*Credential, error) {
	if ok, err := u.agentTables(ctx, false); err != nil {
		return nil, err
	} else if !ok {
		return nil, sql.ErrNoRows
	}
	return scanCredential(u.DB.QueryRowContext(ctx, `SELECT `+credentialColumns+` FROM agent_credentials WHERE id=?`, id))
}

// ResolveBearer never joins users: a shared subject must not widen the grant.
func (u *Users) ResolveBearer(ctx context.Context, token string) (*Principal, error) {
	if !strings.HasPrefix(token, "agt_") || len(token) != 4+base64.RawURLEncoding.EncodedLen(32) {
		return nil, ErrInvalidCredentials
	}
	if ok, err := u.agentTables(ctx, false); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrInvalidCredentials
	}
	hash := tokenHash(token)
	var stored string
	c, err := scanCredential(u.DB.QueryRowContext(ctx, `SELECT `+credentialColumns+`, secret_hash
		FROM agent_credentials WHERE secret_hash=? AND auth_kind='bearer'`, hash), &stored)
	now := time.Now().UnixMilli()
	if err != nil || subtle.ConstantTimeCompare([]byte(hash), []byte(stored)) != 1 ||
		c.Status != "active" || (c.ExpiresMS != 0 && c.ExpiresMS <= now) {
		return nil, ErrInvalidCredentials
	}
	if now-c.LastUsedMS > (5 * time.Minute).Milliseconds() {
		// Best effort. Concurrent first reads must not overwrite a newer stamp.
		u.DB.ExecContext(ctx, `UPDATE agent_credentials SET last_used_ms = ? WHERE id=? AND last_used_ms=?`, now, c.ID, c.LastUsedMS)
	}
	return agentPrincipal(c), nil
}

func agentPrincipal(c *Credential) *Principal {
	pr := &Principal{Authenticated: true, Sub: c.Sub, Username: c.Sub, Roles: c.Roles,
		AuthKind: c.AuthKind, CredentialID: c.ID, Label: c.Label, Sponsor: c.Sponsor, DelegatedBy: c.DelegatedBy}
	// Composition, reactions and templated rules also read Claims directly.
	pr.Claims = requestClaims(pr)
	if len(c.Roles)+len(c.Resources)+len(c.Methods) > 0 {
		pr.Scope = &ScopeCeiling{Roles: c.Roles, Resources: c.Resources, Methods: c.Methods}
	}
	return pr
}

// CredentialActive checks liveness without recording another use.
func (u *Users) CredentialActive(ctx context.Context, id string) bool {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok || id == "" {
		return false
	}
	var one int
	return u.DB.QueryRowContext(ctx, `SELECT 1 FROM agent_credentials WHERE id=? AND status='active'
		AND (expires_ms=0 OR expires_ms>?)`, id, time.Now().UnixMilli()).Scan(&one) == nil
}

// store.Open configures _txlock=immediate. Acquire the writer before
// reading the revocation tree.
func (u *Users) agentWrite(ctx context.Context, fn func(*sql.Tx, time.Time) error) error {
	if ok, err := u.agentTables(ctx, false); err != nil {
		return err
	} else if !ok {
		return sql.ErrNoRows
	}
	tx, err := u.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

// UNION terminates on cycles and traverses previously revoked intermediates.
const descendants = `WITH RECURSIVE descendants(id) AS (
	SELECT id FROM agent_credentials WHERE id=?
	UNION SELECT c.id FROM agent_credentials c JOIN descendants d ON c.parent_cred_id=d.id WHERE ?
) `

func (u *Users) RevokeCredential(ctx context.Context, id string, cascade bool) error {
	return u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error {
		res, err := tx.ExecContext(ctx, descendants+`UPDATE agent_credentials SET status='revoked',
			revoked_ms=CASE WHEN status='active' THEN ? ELSE revoked_ms END
			WHERE id IN (SELECT id FROM descendants)`, id, cascade, now.UnixMilli())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return sql.ErrNoRows
		}
		return nil
	})
}

func (u *Users) RevokeCredentialsBySub(ctx context.Context, sub string) error {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok {
		return err
	}
	return u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_credentials SET status='revoked', revoked_ms=?
			WHERE sub=? AND status='active'`, now.UnixMilli(), sub); err != nil {
			return err
		}
		return nil
	})
}

// PruneAgents retains ended credentials for the same grace period as sessions.
func (u *Users) PruneAgents(ctx context.Context) error {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok {
		return err
	}
	return u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM agent_credentials WHERE (expires_ms > 0 AND expires_ms <= ?1)
				OR (status='revoked' AND revoked_ms <= ?1);`, now.Add(-sessionGrace).UnixMilli())
		return err
	})
}

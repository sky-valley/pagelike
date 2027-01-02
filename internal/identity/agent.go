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
// generation counter. A bearer secret and a signing key are alternatives.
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

CREATE TABLE IF NOT EXISTS agent_knocks (
	id TEXT PRIMARY KEY,
	continuation_hash TEXT UNIQUE,
	user_code TEXT NOT NULL DEFAULT '',
	version INTEGER NOT NULL DEFAULT 1,
	worker_ttl_ms INTEGER NOT NULL DEFAULT 0,
	depth_remaining INTEGER NOT NULL DEFAULT 0,
	max_active_children INTEGER NOT NULL DEFAULT 0,
	max_invites_hour INTEGER NOT NULL DEFAULT 0,
	issuer_id TEXT NOT NULL DEFAULT '',
	parent_cred_id TEXT NOT NULL DEFAULT '',
	auth_kind TEXT NOT NULL DEFAULT 'bearer',
	key_id TEXT,
	public_jwk TEXT,
	sub TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL DEFAULT '',
	message TEXT NOT NULL DEFAULT '',
	roles TEXT NOT NULL DEFAULT '[]',
	resources TEXT NOT NULL DEFAULT '[]',
	methods TEXT NOT NULL DEFAULT '[]',
	sponsor TEXT NOT NULL DEFAULT '',
	invite_id TEXT,
	credential_id TEXT,
	status TEXT NOT NULL DEFAULT 'pending',
	created_ms INTEGER NOT NULL,
	expires_ms INTEGER NOT NULL,
	decided_ms INTEGER,
	decided_by TEXT,
	claimed_ms INTEGER
);
CREATE INDEX IF NOT EXISTS agent_knocks_pending ON agent_knocks(status, expires_ms);

-- Keep the rolling budget even when the janitor removes a spent invite.
CREATE TABLE IF NOT EXISTS agent_issuance (parent_cred_id TEXT NOT NULL, created_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS agent_issuance_parent ON agent_issuance(parent_cred_id, created_ms);

CREATE TABLE IF NOT EXISTS agent_invites (
	issuer_id TEXT NOT NULL DEFAULT '',
	sub TEXT NOT NULL DEFAULT '',
	id TEXT PRIMARY KEY,
	secret_hash TEXT NOT NULL UNIQUE,
	prefix TEXT NOT NULL DEFAULT '',
	parent_cred_id TEXT NOT NULL DEFAULT '',
	sponsor TEXT NOT NULL DEFAULT '',
	delegated_by TEXT NOT NULL DEFAULT '',
	roles TEXT NOT NULL DEFAULT '[]',
	resources TEXT NOT NULL DEFAULT '[]',
	methods TEXT NOT NULL DEFAULT '[]',
	depth_remaining INTEGER NOT NULL DEFAULT 0,
	max_active_children INTEGER NOT NULL DEFAULT 0,
	max_invites_hour INTEGER NOT NULL DEFAULT 0,
	worker_ttl_ms INTEGER NOT NULL DEFAULT 0,
	label TEXT NOT NULL DEFAULT '',
	uses_remaining INTEGER NOT NULL DEFAULT 1,
	created_ms INTEGER NOT NULL,
	expires_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS agent_invites_parent ON agent_invites(parent_cred_id, created_ms);
CREATE INDEX IF NOT EXISTS agent_invites_expires ON agent_invites(expires_ms);

CREATE TABLE IF NOT EXISTS agent_nonces (
	key_id TEXT NOT NULL,
	nonce TEXT NOT NULL,
	expires_ms INTEGER NOT NULL,
	PRIMARY KEY (key_id, nonce)
);
CREATE INDEX IF NOT EXISTS agent_nonces_expires ON agent_nonces(expires_ms);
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
	KeyID, PublicJWK                                  string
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
var ErrInvalidSub = errors.New("identity: invalid agent subject")

// R-PERM-SUBJECT reserves this namespace for server-assigned identities.
func delegatedName(sub string) bool { return strings.HasPrefix(strings.ToLower(sub), "ag_") }

// ValidateSub rejects reserved names, actor syntax and membership tokens.
func ValidateSub(sub string) error {
	if delegatedName(sub) || !agentSubject.MatchString(sub) || strings.EqualFold(sub, "users") || strings.EqualFold(sub, "authenticated") {
		return ErrInvalidSub
	}
	return nil
}

// agentTables reports whether this site has agent tables, and makes them
// first when create is set. A site has them from its first credential, knock
// or invite and not before: most sites never use agent sign-in, and a managed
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
	err := u.DB.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type='table' AND name='agent_invites'`).Scan(&one)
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
	return mintCredential(ctx, u.DB, o, time.Now(), nil)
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

func mintCredential(ctx context.Context, db agentDB, o CredentialOptions, now time.Time, proof *SignatureProof) (string, *Credential, error) {
	if o.ParentCredID == "" {
		if err := ValidateSub(o.Sub); err != nil {
			return "", nil, err
		}
	}
	if o.TTL < 0 || o.DepthRemaining < 0 || o.MaxActiveChildren < 0 || o.MaxInvitesHour < 0 {
		return "", nil, errors.New("identity: negative credential lifetime or limit")
	}
	var token, hash string
	c := &Credential{
		ID: randHex(16), Sub: o.Sub, AuthKind: "bearer",
		Roles: o.Roles, Resources: o.Resources, Methods: o.Methods,
		Sponsor: o.Sponsor, DelegatedBy: o.DelegatedBy, ParentCredID: o.ParentCredID,
		DepthRemaining: o.DepthRemaining, MaxActiveChildren: o.MaxActiveChildren, MaxInvitesHour: o.MaxInvitesHour,
		Status: "active", Label: cleanText(o.Label, 64), CreatedMS: now.UnixMilli(),
	}
	// Only the mint knows the child ID. Never trust a supplied subject,
	// including one stored in an older invite or approved knock.
	if o.ParentCredID != "" {
		c.Sub = "ag_" + c.ID
	}
	if proof == nil {
		token = agentToken("agt_")
		hash = tokenHash(token)
		c.Prefix = token[:12]
	} else {
		c.AuthKind, c.KeyID, c.PublicJWK = "http-sig", proof.keyID, proof.jwk
	}
	if o.TTL > 0 {
		c.ExpiresMS = now.Add(o.TTL).UnixMilli()
	}
	res, err := db.ExecContext(ctx, `INSERT INTO agent_credentials
		(id, sub, auth_kind, prefix, secret_hash, key_id, public_jwk, roles, resources, methods, sponsor, delegated_by,
		 parent_cred_id, depth_remaining, max_active_children, max_invites_hour, label, created_ms, expires_ms)
		VALUES (?,?,?,?,nullif(?,''),nullif(?,''),nullif(?,''),?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(key_id) DO NOTHING`,
		c.ID, c.Sub, c.AuthKind, c.Prefix, hash, c.KeyID, c.PublicJWK, stringArray(c.Roles), stringArray(c.Resources),
		stringArray(c.Methods), c.Sponsor, c.DelegatedBy, c.ParentCredID, c.DepthRemaining,
		c.MaxActiveChildren, c.MaxInvitesHour, c.Label, c.CreatedMS, c.ExpiresMS)
	if err != nil {
		return "", nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", nil, ErrConflict
	}
	return token, c, nil
}

const credentialColumns = `id, sub, auth_kind, prefix, roles, resources, methods, sponsor, delegated_by,
	parent_cred_id, depth_remaining, max_active_children, max_invites_hour, status, label,
	created_ms, expires_ms, revoked_ms, last_used_ms, coalesce(key_id,''),coalesce(public_jwk,'')`

func scanCredential(row interface{ Scan(...any) error }, extra ...any) (*Credential, error) {
	var c Credential
	var roles, resources, methods string
	fields := []any{&c.ID, &c.Sub, &c.AuthKind, &c.Prefix, &roles, &resources, &methods, &c.Sponsor,
		&c.DelegatedBy, &c.ParentCredID, &c.DepthRemaining, &c.MaxActiveChildren, &c.MaxInvitesHour,
		&c.Status, &c.Label, &c.CreatedMS, &c.ExpiresMS, &c.RevokedMS, &c.LastUsedMS, &c.KeyID, &c.PublicJWK}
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
	return u.listCredentials(ctx, "", false)
}

// CredentialTree confines management queries to this credential and,
// for delegators, its descendants.
func (u *Users) CredentialTree(ctx context.Context, root string, recursive bool) ([]Credential, error) {
	if root == "" {
		return nil, ErrAdmission
	}
	return u.listCredentials(ctx, root, recursive)
}

func (u *Users) listCredentials(ctx context.Context, root string, recursive bool) ([]Credential, error) {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok {
		return nil, err
	}
	q := `SELECT ` + credentialColumns + ` FROM agent_credentials`
	var args []any
	if root != "" {
		q = descendants + q + " WHERE id IN (SELECT id FROM descendants)"
		args = []any{root, recursive}
	}
	rows, err := u.DB.QueryContext(ctx, q+" ORDER BY created_ms, id", args...)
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
	touchCredential(ctx, u.DB, c, now)
	return agentPrincipal(c), nil
}

func touchCredential(ctx context.Context, db agentDB, c *Credential, now int64) {
	if now-c.LastUsedMS > (5 * time.Minute).Milliseconds() {
		// Best effort. Concurrent first reads must not overwrite a newer stamp.
		db.ExecContext(ctx, `UPDATE agent_credentials SET last_used_ms = ? WHERE id=? AND last_used_ms=?`, now, c.ID, c.LastUsedMS)
	}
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

// agentWrite changes agent state that is already there: on a site without
// agent tables there is no such row, which it says as sql.ErrNoRows.
func (u *Users) agentWrite(ctx context.Context, fn func(*sql.Tx, time.Time) error) error {
	return u.agentTx(ctx, false, fn)
}

// agentCreate is agentWrite for what may be a site's first agent state.
func (u *Users) agentCreate(ctx context.Context, fn func(*sql.Tx, time.Time) error) error {
	return u.agentTx(ctx, true, fn)
}

// store.Open configures _txlock=immediate. Acquire the writer before
// reading any admission limits, liveness or version preconditions.
func (u *Users) agentTx(ctx context.Context, create bool, fn func(*sql.Tx, time.Time) error) error {
	if ok, err := u.agentTables(ctx, create); err != nil {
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
	return u.RevokeManaged(ctx, id, Approver{Sub: "cli"}, true, &cascade)
}

// RevokeManaged checks the credential-backed actor and the target tree
// under the same write lock as revocation. A nil cascade uses the target's depth.
func (u *Users) RevokeManaged(ctx context.Context, id string, by Approver, operator bool, cascade *bool) error {
	return u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error {
		if by.CredentialID != "" {
			c, err := activeIssuer(ctx, tx, by.CredentialID, now)
			if err != nil {
				return err
			}
			if c.ParentCredID != "" {
				operator = false
			}
			if !operator && c.ID != id {
				if c.DepthRemaining <= 0 {
					return ErrAdmission
				}
				var inTree bool
				if err := tx.QueryRowContext(ctx, descendants+`SELECT EXISTS(SELECT 1 FROM descendants WHERE id=?)`, c.ID, true, id).Scan(&inTree); err != nil {
					return err
				}
				if !inTree {
					return ErrAdmission
				}
			}
		} else if !operator {
			return ErrAdmission
		}
		var recursive bool
		if cascade == nil {
			if err := tx.QueryRowContext(ctx, `SELECT depth_remaining>0 FROM agent_credentials WHERE id=?`, id).Scan(&recursive); err != nil {
				return err
			}
		} else {
			recursive = *cascade
		}
		res, err := tx.ExecContext(ctx, descendants+`UPDATE agent_credentials SET status='revoked',
			revoked_ms=CASE WHEN status='active' THEN ? ELSE revoked_ms END
			WHERE id IN (SELECT id FROM descendants)`, id, recursive, now.UnixMilli())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return sql.ErrNoRows
		}
		return invalidateDelegations(ctx, tx, now)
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
		return invalidateDelegations(ctx, tx, now)
	})
}

func invalidateDelegations(ctx context.Context, tx *sql.Tx, now time.Time) error {
	const revoked = `(SELECT id FROM agent_credentials WHERE status='revoked')`
	if _, err := tx.ExecContext(ctx, `UPDATE agent_knocks SET status='denied', continuation_hash=NULL,
		version=version+1, decided_ms=? WHERE claimed_ms IS NULL AND status IN ('pending','approved')
		AND (issuer_id IN `+revoked+` OR parent_cred_id IN `+revoked+` OR invite_id IN (SELECT id FROM agent_invites WHERE parent_cred_id IN `+revoked+`))`, now.UnixMilli()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM agent_invites WHERE issuer_id IN `+revoked+` OR parent_cred_id IN `+revoked)
	return err
}

// PruneAgents retains ended credentials for the same grace period as sessions.
func (u *Users) PruneAgents(ctx context.Context) error {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok {
		return err
	}
	return u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error {
		if err := expireKnocks(ctx, tx, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			DELETE FROM agent_nonces WHERE expires_ms < (?1/1000)*1000;
			DELETE FROM agent_knocks WHERE continuation_hash IS NULL AND (claimed_ms IS NOT NULL OR status IN ('denied','expired')) AND COALESCE(claimed_ms,decided_ms) <= ?2;
			DELETE FROM agent_invites WHERE expires_ms <= ?1 OR uses_remaining <= 0;
			DELETE FROM agent_issuance WHERE created_ms <= ?3;
			DELETE FROM agent_credentials WHERE (expires_ms > 0 AND expires_ms <= ?2)
				OR (status='revoked' AND revoked_ms <= ?2);`, now.UnixMilli(), now.Add(-sessionGrace).UnixMilli(), now.Add(-time.Hour).UnixMilli())
		return err
	})
}

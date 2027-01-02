package identity

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

type KnockRequest struct {
	Proof                       *SignatureProof
	Sub, Label, Message, Invite string
	Roles, Resources, Methods   []string
}

type Knock struct {
	AuthKind, KeyID, PublicJWK                             string
	ID, Status, Message, DecidedBy, IssuerID, CredentialID string
	Grant                                                  CredentialOptions
	Version                                                int
	CreatedMS, ExpiresMS, DecidedMS, ClaimedMS             int64
	// AccountName: the name asked for is a local account's. AgentName: it is
	// held by an active agent credential. Read with the knock for its
	// reviewer, never told to the requester.
	AccountName bool
	AgentName   bool
}

// Unrestricted reports a grant with no ceiling of its own: its holder may
// do whatever the site's rules give its name.
func (g CredentialOptions) Unrestricted() bool {
	return len(g.Roles)+len(g.Resources)+len(g.Methods) == 0
}

type canonicalKnockAction struct {
	KnockID   string   `json:"knock_id"`
	Sub       string   `json:"sub"`
	AuthKind  string   `json:"auth_kind"`
	KeyID     string   `json:"key_id"`
	Roles     []string `json:"roles"`
	Resources []string `json:"resources"`
	Methods   []string `json:"methods"`
}

// ApprovalDigest binds the reviewed action, excluding requester prose
// and preserving the original order and spelling for display (R-PERM-APPROVAL).
func (k *Knock) ApprovalDigest() string {
	canonical := func(values []string, uppercase bool) []string {
		out := make([]string, 0, len(values))
		out = append(out, values...)
		if uppercase {
			for i, v := range out {
				out[i] = strings.ToUpper(v)
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	g := k.Grant
	action := canonicalKnockAction{
		KnockID: k.ID, Sub: g.Sub, AuthKind: k.AuthKind, KeyID: k.KeyID,
		Roles: canonical(g.Roles, false), Resources: canonical(g.Resources, false),
		Methods: canonical(g.Methods, true),
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(action) // Only strings and string slices, written to memory.
	sum := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// AdmissionResult contains transient secrets. Never use it for listing.
type AdmissionResult struct {
	Knock                                    *Knock
	Credential                               *Credential
	UserCode, ContinuationToken, AccessToken string
}

func pairingCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var b [8]byte
	rand.Read(b[:])
	for i, x := range b {
		b[i] = alphabet[x&31]
	}
	return string(b[:4]) + "-" + string(b[4:])
}

func expireKnocks(ctx context.Context, tx *sql.Tx, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE agent_knocks SET status='expired',continuation_hash=NULL,version=version+1,decided_ms=?
 WHERE expires_ms<=? AND status IN ('pending','approved') AND claimed_ms IS NULL`, now.UnixMilli(), now.UnixMilli())
	return err
}

func (u *Users) CreateKnock(ctx context.Context, a Admission, in KnockRequest) (*AdmissionResult, error) {
	if in.Proof == nil && !a.AllowBearerKnock {
		return nil, ErrAdmission
	}
	if a.Mode != "open" && (a.Mode != "invite-only" || in.Invite == "") {
		return nil, ErrAdmission
	}
	if in.Invite == "" {
		if err := ValidateSub(in.Sub); err != nil {
			return nil, err
		}
	}
	if a.KnockTTL == 0 {
		a.KnockTTL = 15 * time.Minute
	}
	if a.MaxPending == 0 {
		a.MaxPending = 64
	}
	if a.KnockTTL < time.Millisecond {
		return nil, ErrGrant
	}
	in.Label = cleanText(in.Label, 64)
	var out *AdmissionResult
	err := u.agentCreate(ctx, func(tx *sql.Tx, now time.Time) error {
		if in.Proof != nil {
			if err := in.Proof.record(ctx, tx, now); err != nil {
				return err
			}
			var exists bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent_credentials WHERE key_id=?)", in.Proof.keyID).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrConflict
			}
		}
		if in.Invite != "" {
			var err error
			out, err = redeemInvite(ctx, tx, now, a, in)
			return err
		}
		if err := expireKnocks(ctx, tx, now); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM agent_knocks WHERE status='pending'").Scan(&n); err != nil {
			return err
		}
		if n >= a.MaxPending {
			return ErrTooManyPending
		}
		k := &Knock{ID: randHex(16), Version: 1, Status: "pending", Message: cleanText(in.Message, 240),
			Grant:     CredentialOptions{Sub: in.Sub, Label: in.Label, Roles: in.Roles, Resources: in.Resources, Methods: in.Methods},
			CreatedMS: now.UnixMilli(), ExpiresMS: now.Add(a.KnockTTL).UnixMilli()}
		out = &AdmissionResult{Knock: k, UserCode: pairingCode()}
		var hash string
		if in.Proof == nil {
			k.AuthKind = "bearer"
			out.ContinuationToken = agentToken("kct_")
			hash = tokenHash(out.ContinuationToken)
		} else {
			k.AuthKind, k.KeyID, k.PublicJWK = "http-sig", in.Proof.keyID, in.Proof.jwk
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO agent_knocks(id,user_code,continuation_hash,auth_kind,key_id,public_jwk,sub,label,message,roles,resources,methods,created_ms,expires_ms)
   VALUES(?,?,nullif(?,''),?,nullif(?,''),nullif(?,''),?,?,?,?,?,?,?,?)`, k.ID, out.UserCode, hash, k.AuthKind, k.KeyID, k.PublicJWK, in.Sub, in.Label, k.Message, stringArray(in.Roles), stringArray(in.Resources), stringArray(in.Methods), k.CreatedMS, k.ExpiresMS)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

const knockColumns = `id,version,status,sub,label,message,roles,resources,methods,sponsor,parent_cred_id,issuer_id,
 worker_ttl_ms,depth_remaining,max_active_children,max_invites_hour,created_ms,expires_ms,
 coalesce(decided_ms,0),coalesce(decided_by,''),coalesce(claimed_ms,0),coalesce(credential_id,''),auth_kind,coalesce(key_id,''),coalesce(public_jwk,''),
 EXISTS(SELECT 1 FROM users WHERE users.sub=agent_knocks.sub),
 EXISTS(SELECT 1 FROM agent_credentials WHERE agent_credentials.sub=agent_knocks.sub AND agent_credentials.status='active' AND (agent_credentials.expires_ms=0 OR agent_credentials.expires_ms>?))`

func scanKnock(row interface{ Scan(...any) error }, extra ...any) (*Knock, error) {
	var k Knock
	var roles, resources, methods string
	var ttl int64
	g := &k.Grant
	dest := []any{&k.ID, &k.Version, &k.Status, &g.Sub, &g.Label, &k.Message, &roles, &resources, &methods, &g.Sponsor, &g.ParentCredID, &k.IssuerID,
		&ttl, &g.DepthRemaining, &g.MaxActiveChildren, &g.MaxInvitesHour, &k.CreatedMS, &k.ExpiresMS, &k.DecidedMS, &k.DecidedBy, &k.ClaimedMS, &k.CredentialID, &k.AuthKind, &k.KeyID, &k.PublicJWK, &k.AccountName, &k.AgentName}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	if g.ParentCredID != "" {
		g.DelegatedBy = k.DecidedBy
	}
	return &k, decodeGrant(g, roles, resources, methods, ttl)
}

func (u *Users) GetKnock(ctx context.Context, id string) (*Knock, error) {
	if ok, err := u.agentTables(ctx, false); err != nil {
		return nil, err
	} else if !ok {
		return nil, sql.ErrNoRows
	}
	return scanKnock(u.DB.QueryRowContext(ctx, `SELECT `+knockColumns+` FROM agent_knocks WHERE id=?`, time.Now().UnixMilli(), id))
}

func (u *Users) ListKnocks(ctx context.Context) ([]Knock, error) {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok {
		return nil, err
	}
	if err := u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error { return expireKnocks(ctx, tx, now) }); err != nil {
		return nil, err
	}
	rows, err := u.DB.QueryContext(ctx, `SELECT `+knockColumns+` FROM agent_knocks ORDER BY created_ms,id`, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Knock
	for rows.Next() {
		k, err := scanKnock(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *k)
	}
	return out, rows.Err()
}

func (u *Users) ApproveKnock(ctx context.Context, id string, expectedVersion int, userCode, expectedDigest string, by Approver, a Admission, grant CredentialOptions) (*Knock, error) {
	return u.decideKnock(ctx, id, expectedVersion, expectedDigest, by, func(tx *sql.Tx, now time.Time, k *Knock, code string) error {
		if code == "" || subtle.ConstantTimeCompare([]byte(userCode), []byte(code)) != 1 {
			return ErrCode
		}
		requested := k.Grant
		if by.Delegator {
			if grant.Sub != "" {
				return ErrDelegatedSub
			}
			// The pending digest covered the requested name. The approved
			// grant stays unnamed until the child claims its credential.
			k.AccountName, k.AgentName = false, false
		} else if grant.Sub == "" {
			if k.AccountName || k.AgentName {
				return ErrSubTaken
			}
			grant.Sub = requested.Sub
		} else {
			if err := ValidateSub(grant.Sub); err != nil {
				return err
			}
			var err error
			if k.AccountName, err = accountName(ctx, tx, grant.Sub); err != nil {
				return err
			}
			if k.AgentName, err = activeAgentName(ctx, tx, now, grant.Sub); err != nil {
				return err
			}
		}
		grant.Label = requested.Label
		if grant.Roles == nil {
			grant.Roles = requested.Roles
		}
		if grant.Resources == nil {
			grant.Resources = requested.Resources
		}
		if grant.Methods == nil {
			grant.Methods = requested.Methods
		}
		if !a.subset(requested.Roles, requested.Resources, requested.Methods, grant) {
			return ErrGrant
		}
		if err := a.constrain(ctx, tx, now, by, &grant, false, false); err != nil {
			return err
		}
		k.Status, k.Grant, k.IssuerID = "approved", grant, by.CredentialID
		if by.Delegator {
			k.DecidedBy = grant.DelegatedBy
		}
		return nil
	})
}

func (u *Users) DenyKnock(ctx context.Context, id string, expectedVersion int, by Approver) (*Knock, error) {
	return u.decideKnock(ctx, id, expectedVersion, "", by, nil)
}

func (u *Users) decideKnock(ctx context.Context, id string, version int, expectedDigest string, by Approver, approve func(*sql.Tx, time.Time, *Knock, string) error) (*Knock, error) {
	var k *Knock
	err := u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error {
		var code string
		var err error
		k, err = scanKnock(tx.QueryRowContext(ctx, `SELECT `+knockColumns+`,user_code FROM agent_knocks WHERE id=?`, now.UnixMilli(), id), &code)
		if err != nil {
			return err
		}
		if k.Version != version || k.Status != "pending" {
			return ErrVersion
		}
		if k.ExpiresMS <= now.UnixMilli() {
			return ErrGone
		}
		k.DecidedBy, k.DecidedMS = by.Sub, now.UnixMilli()
		if approve != nil {
			if subtle.ConstantTimeCompare([]byte(expectedDigest), []byte(k.ApprovalDigest())) != 1 {
				return ErrDigest
			}
			if err := approve(tx, now, k, code); err != nil {
				return err
			}
		} else {
			if by.CredentialID != "" {
				c, err := activeIssuer(ctx, tx, by.CredentialID, now)
				if err != nil {
					return err
				}
				if c.ParentCredID != "" {
					return ErrAdmission
				}
			}
			k.Status = "denied"
		}
		g := k.Grant
		k.Version++
		_, err = tx.ExecContext(ctx, `UPDATE agent_knocks SET status=?,version=?,decided_ms=?,decided_by=?,sub=?,roles=?,resources=?,methods=?,
    sponsor=?,parent_cred_id=?,issuer_id=?,worker_ttl_ms=?,depth_remaining=?,max_active_children=?,max_invites_hour=?,
    continuation_hash=CASE WHEN ?='denied' THEN NULL ELSE continuation_hash END WHERE id=?`,
			k.Status, k.Version, k.DecidedMS, k.DecidedBy, g.Sub, stringArray(g.Roles), stringArray(g.Resources), stringArray(g.Methods),
			g.Sponsor, g.ParentCredID, k.IssuerID, g.TTL.Milliseconds(), g.DepthRemaining, g.MaxActiveChildren, g.MaxInvitesHour, k.Status, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return k, nil
}

// PollKnock never persists a plaintext token. The claim, mint and link
// either all commit or all roll back, including on quota failure.
func (u *Users) PollKnock(ctx context.Context, id, token string) (*AdmissionResult, error) {
	return u.pollKnock(ctx, id, token, nil)
}

func (u *Users) PollSignedKnock(ctx context.Context, id string, proof *SignatureProof) (*AdmissionResult, error) {
	if proof == nil {
		return nil, ErrInvalidCredentials
	}
	return u.pollKnock(ctx, id, "", proof)
}

func (u *Users) pollKnock(ctx context.Context, id, token string, proof *SignatureProof) (*AdmissionResult, error) {
	var out AdmissionResult
	err := u.agentWrite(ctx, func(tx *sql.Tx, now time.Time) error {
		var hash string
		k, err := scanKnock(tx.QueryRowContext(ctx, `SELECT `+knockColumns+`,coalesce(continuation_hash,'') FROM agent_knocks WHERE id=?`, now.UnixMilli(), id), &hash)
		if err != nil {
			return err
		}
		out.Knock = k
		if proof != nil {
			if k.AuthKind != "http-sig" || k.KeyID != proof.keyID || k.PublicJWK != proof.jwk {
				return ErrInvalidCredentials
			}
			if err := proof.record(ctx, tx, now); err != nil {
				return err
			}
			if k.ClaimedMS != 0 {
				out.Credential, err = scanCredential(tx.QueryRowContext(ctx, `SELECT `+credentialColumns+` FROM agent_credentials WHERE id=? AND key_id=?`, k.CredentialID, k.KeyID))
				return err
			}
		} else if k.AuthKind != "bearer" {
			return ErrInvalidCredentials
		}
		if k.ClaimedMS == 0 && (k.Status == "pending" || k.Status == "approved") && k.ExpiresMS <= now.UnixMilli() {
			k.Status = "expired"
			return expireKnocks(ctx, tx, now)
		}
		// Terminal bearer rows intentionally no longer have a verifier.
		if k.Status == "denied" || k.Status == "expired" || k.ClaimedMS != 0 {
			return nil
		}
		if proof == nil && subtle.ConstantTimeCompare([]byte(tokenHash(token)), []byte(hash)) != 1 {
			return ErrInvalidCredentials
		}
		if k.Status == "pending" {
			return nil
		}
		if k.Status != "approved" {
			return ErrAdmission
		}
		res, err := tx.ExecContext(ctx, `UPDATE agent_knocks SET claimed_ms=?,continuation_hash=NULL,version=version+1
    WHERE id=? AND status='approved' AND claimed_ms IS NULL`, now.UnixMilli(), id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrGone
		}
		g := k.Grant
		if g.ParentCredID != "" {
			parent, err := activeIssuer(ctx, tx, g.ParentCredID, now)
			if err != nil {
				return err
			}
			if parent.DepthRemaining <= g.DepthRemaining {
				return ErrAdmission
			}
			if parent.ExpiresMS != 0 {
				g.TTL = min(g.TTL, time.Duration(parent.ExpiresMS-now.UnixMilli())*time.Millisecond)
			}
			if err := childCapacity(ctx, tx, parent, now); err != nil {
				return err
			}
		} else if k.IssuerID != "" {
			if _, err := activeIssuer(ctx, tx, k.IssuerID, now); err != nil {
				return err
			}
		}
		if g.TTL <= 0 {
			return ErrGrant
		}
		out.AccessToken, out.Credential, err = mintCredential(ctx, tx, g, now, proof)
		if err != nil {
			return err
		}
		k.CredentialID, k.ClaimedMS = out.Credential.ID, now.UnixMilli()
		k.Version++
		_, err = tx.ExecContext(ctx, `UPDATE agent_knocks SET credential_id=? WHERE id=?`, k.CredentialID, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	if out.Knock.Status == "denied" {
		return nil, ErrAdmission
	}
	if out.Knock.Status == "expired" || out.Knock.ClaimedMS != 0 && out.Credential == nil {
		return nil, ErrGone
	}
	return &out, nil
}

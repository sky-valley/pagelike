package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

var (
	ErrConflict       = errors.New("identity: signing key already registered")
	ErrAdmission      = errors.New("identity: admission denied")
	ErrTooManyPending = errors.New("identity: too many pending knocks")
	ErrGrant          = errors.New("identity: invalid or excessive grant")
	ErrQuota          = errors.New("identity: delegation quota exceeded")
	ErrVersion        = errors.New("identity: stale knock version")
	ErrCode           = errors.New("identity: invalid pairing code")
	ErrDigest         = errors.New("identity: approval digest mismatch")
	ErrGone           = errors.New("identity: knock expired or claimed")
	ErrDelegatedSub   = errors.New("identity: delegated credentials receive a server-assigned ag_<id> sub; omit sub and pass label for a display name and use roles for AuthorizationRules")
	// ErrSubTaken: the name is held by an existing account or active agent
	// credential, and whoever carries it has what the site's rules give that
	// subject. Only an operator who names it themselves gives it to an agent.
	ErrSubTaken = errors.New("identity: that name is held by an existing account or active agent credential; an operator may approve it by naming the sub themselves")
)

// Admission contains only site policy. Never populate it from a request.
type Admission struct {
	Mode                             string
	AllowBearerKnock                 bool
	MaxPending                       int
	KnockTTL, WorkerTTL, MaxChildTTL time.Duration
	GlobCovers                       func(string, string) bool
}

// Approver distinguishes explicit operator authority from delegation.
// Both kinds of credential-backed decisions retain the issuing ID.
type Approver struct {
	Sub, CredentialID string
	Delegator         bool
}

var ansi = regexp.MustCompile(`(?:\x1b\[|\x{9b})[0-?]*[ -/]*[@-~]|(?:\x1b\]|\x{9d})[^\x07\x1b]*(?:\x07|\x1b\\|$)|\x1b[ -/]*[@-~]`)

func cleanText(v string, limit int) string {
	v = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == '<' || r == '>' || unicode.In(r, unicode.Cc, unicode.Cf):
			return -1
		}
		return r
	}, ansi.ReplaceAllString(v, ""))
	rs := []rune(strings.Join(strings.Fields(v), " "))
	return strings.TrimSpace(string(rs[:min(limit, len(rs))]))
}

func activeIssuer(ctx context.Context, tx *sql.Tx, id string, now time.Time) (*Credential, error) {
	c, err := scanCredential(tx.QueryRowContext(ctx, `SELECT `+credentialColumns+` FROM agent_credentials WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAdmission
	}
	if err != nil {
		return nil, err
	}
	if c.Status != "active" || c.ExpiresMS != 0 && c.ExpiresMS <= now.UnixMilli() {
		return nil, ErrAdmission
	}
	return c, nil
}

// constrain is used both before issuing a grant and again at redemption.
// Re-read the parent and count children on the same writer as the insert.
// When inherit is true (invite creation), nil Roles/Resources/Methods inherit
// the delegator's own ceiling instead of widening or dropping access.
func (a Admission) constrain(ctx context.Context, tx *sql.Tx, now time.Time, by Approver, g *CredentialOptions, redeeming, inherit bool) error {
	if g.TTL < 0 || g.DepthRemaining < 0 || g.MaxActiveChildren < 0 || g.MaxInvitesHour < 0 {
		return ErrGrant
	}
	defaultTTL := g.TTL == 0
	if defaultTTL {
		g.TTL = a.WorkerTTL
	}
	if g.TTL == 0 {
		g.TTL = 4 * time.Hour
	}
	limit := a.MaxChildTTL
	if limit == 0 || limit > 24*time.Hour {
		limit = 24 * time.Hour
	}
	if defaultTTL {
		g.TTL = min(g.TTL, limit)
	}
	if g.TTL < time.Millisecond || g.TTL > limit {
		return ErrGrant
	}
	if !redeeming {
		g.Sponsor, g.ParentCredID, g.DelegatedBy = by.Sub, "", ""
	}
	var parent *Credential
	if by.CredentialID != "" {
		var err error
		parent, err = activeIssuer(ctx, tx, by.CredentialID, now)
		if err != nil {
			return err
		}
		if !by.Delegator && parent.ParentCredID != "" {
			return ErrAdmission
		}
	}
	if !by.Delegator {
		return nil
	}
	if parent == nil || parent.DepthRemaining <= 0 || g.DepthRemaining > parent.DepthRemaining-1 {
		return ErrGrant
	}
	if inherit {
		if g.Roles == nil {
			g.Roles = slices.Clone(parent.Roles)
		}
		if g.Resources == nil {
			g.Resources = slices.Clone(parent.Resources)
		}
		if g.Methods == nil {
			g.Methods = slices.Clone(parent.Methods)
		}
	}
	// An empty role set grants no roles, even for a root delegator.
	if len(parent.Roles) == 0 && len(g.Roles) > 0 {
		return ErrGrant
	}
	if !a.subset(parent.Roles, parent.Resources, parent.Methods, *g) {
		return ErrGrant
	}
	if parent.ExpiresMS > 0 && now.Add(g.TTL).UnixMilli() > parent.ExpiresMS {
		if !defaultTTL && !redeeming {
			return ErrGrant
		}
		g.TTL = time.Duration(parent.ExpiresMS-now.UnixMilli()) * time.Millisecond
	}
	if err := childCapacity(ctx, tx, parent, now); err != nil {
		return err
	}
	g.Sponsor, g.DelegatedBy, g.ParentCredID = parent.Sponsor, parent.Sub, parent.ID
	g.DepthRemaining = parent.DepthRemaining - 1
	if g.MaxActiveChildren > parent.MaxActiveChildren || g.MaxInvitesHour > parent.MaxInvitesHour {
		return ErrGrant
	}
	if g.DepthRemaining > 0 {
		if g.MaxActiveChildren == 0 {
			g.MaxActiveChildren = parent.MaxActiveChildren
		}
		if g.MaxInvitesHour == 0 {
			g.MaxInvitesHour = parent.MaxInvitesHour
		}
	}
	return nil
}

// accountName reports whether sub is a local account's name.
func accountName(ctx context.Context, tx *sql.Tx, sub string) (bool, error) {
	var taken bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE sub=?)`, sub).Scan(&taken)
	return taken, err
}

// activeAgentName reports whether sub is held by an active agent credential.
func activeAgentName(ctx context.Context, tx *sql.Tx, now time.Time, sub string) (bool, error) {
	var taken bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_credentials WHERE sub=? AND status='active' AND (expires_ms=0 OR expires_ms>?))`, sub, now.UnixMilli()).Scan(&taken)
	return taken, err
}

func (a Admission) subset(roles, resources, methods []string, g CredentialOptions) bool {
	if len(roles) > 0 {
		for _, r := range g.Roles {
			if !slices.Contains(roles, r) {
				return false
			}
		}
	}
	if len(resources) > 0 {
		if len(g.Resources) == 0 || a.GlobCovers == nil {
			return false
		}
		// ScopeAllows rejects the whole ceiling if any pattern is invalid.
		for _, p := range resources {
			if !a.GlobCovers(p, p) {
				return false
			}
		}
		for _, child := range g.Resources {
			if !slices.ContainsFunc(resources, func(p string) bool { return a.GlobCovers(p, child) }) {
				return false
			}
		}
	}
	if len(methods) > 0 {
		if len(g.Methods) == 0 {
			return false
		}
		for _, m := range g.Methods {
			if !slices.ContainsFunc(methods, func(p string) bool { return p == "*" || strings.EqualFold(p, m) }) {
				return false
			}
		}
	}
	return true
}

type Invite struct {
	ID, Prefix, IssuerID string
	Grant                CredentialOptions
	UsesRemaining        int
	CreatedMS, ExpiresMS int64
}

const inviteColumns = `id,prefix,issuer_id,sub,parent_cred_id,sponsor,delegated_by,roles,resources,methods,
 depth_remaining,max_active_children,max_invites_hour,worker_ttl_ms,label,uses_remaining,created_ms,expires_ms`

func decodeGrant(g *CredentialOptions, roles, resources, methods string, ttl int64) error {
	if json.Unmarshal([]byte(roles), &g.Roles) != nil || g.Roles == nil ||
		json.Unmarshal([]byte(resources), &g.Resources) != nil || g.Resources == nil ||
		json.Unmarshal([]byte(methods), &g.Methods) != nil || g.Methods == nil {
		return ErrGrant
	}
	g.TTL = time.Duration(ttl) * time.Millisecond
	return nil
}

func scanInvite(row interface{ Scan(...any) error }) (*Invite, error) {
	var v Invite
	var roles, resources, methods string
	var ttl int64
	g := &v.Grant
	if err := row.Scan(&v.ID, &v.Prefix, &v.IssuerID, &g.Sub, &g.ParentCredID, &g.Sponsor, &g.DelegatedBy, &roles, &resources, &methods,
		&g.DepthRemaining, &g.MaxActiveChildren, &g.MaxInvitesHour, &ttl, &g.Label, &v.UsesRemaining, &v.CreatedMS, &v.ExpiresMS); err != nil {
		return nil, err
	}
	return &v, decodeGrant(g, roles, resources, methods, ttl)
}

func (u *Users) CreateInvite(ctx context.Context, a Admission, by Approver, g CredentialOptions, uses int, ttl time.Duration) (*Invite, string, error) {
	if by.Delegator && g.Sub != "" {
		return nil, "", ErrDelegatedSub
	}
	if uses == 0 {
		uses = 1
	}
	if ttl == 0 {
		ttl = 15 * time.Minute
	}
	if uses < 1 || uses > 10 || ttl < time.Millisecond || ttl > time.Hour {
		return nil, "", ErrGrant
	}
	if g.Sub != "" && ValidateSub(g.Sub) != nil {
		return nil, "", ErrInvalidSub
	}
	g.Label = cleanText(g.Label, 64)
	token := agentToken("inv_")
	v := &Invite{ID: randHex(16), IssuerID: by.CredentialID, Prefix: token[:12], UsesRemaining: uses}
	err := u.agentCreate(ctx, func(tx *sql.Tx, now time.Time) error {
		if err := a.constrain(ctx, tx, now, by, &g, false, true); err != nil {
			return err
		}
		if g.ParentCredID != "" {
			var used, limit int
			if err := tx.QueryRowContext(ctx, `SELECT max_invites_hour,(SELECT COUNT(*) FROM agent_issuance WHERE parent_cred_id=? AND created_ms>?)
    FROM agent_credentials WHERE id=?`, g.ParentCredID, now.Add(-time.Hour).UnixMilli(), g.ParentCredID).Scan(&limit, &used); err != nil {
				return err
			}
			if used >= limit {
				return ErrQuota
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO agent_issuance VALUES (?,?)`, g.ParentCredID, now.UnixMilli()); err != nil {
				return err
			}
		}
		v.Grant, v.CreatedMS, v.ExpiresMS = g, now.UnixMilli(), now.Add(ttl).UnixMilli()
		_, err := tx.ExecContext(ctx, `INSERT INTO agent_invites (`+inviteColumns+`,secret_hash) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			v.ID, v.Prefix, v.IssuerID, g.Sub, g.ParentCredID, g.Sponsor, g.DelegatedBy, stringArray(g.Roles), stringArray(g.Resources), stringArray(g.Methods),
			g.DepthRemaining, g.MaxActiveChildren, g.MaxInvitesHour, g.TTL.Milliseconds(), g.Label, uses, v.CreatedMS, v.ExpiresMS, tokenHash(token))
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return v, token, nil
}

func (u *Users) ListInvites(ctx context.Context) ([]Invite, error) {
	if ok, err := u.agentTables(ctx, false); err != nil || !ok {
		return nil, err
	}
	rows, err := u.DB.QueryContext(ctx, `SELECT `+inviteColumns+` FROM agent_invites ORDER BY created_ms,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var vs []Invite
	for rows.Next() {
		v, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		vs = append(vs, *v)
	}
	return vs, rows.Err()
}

func redeemInvite(ctx context.Context, tx *sql.Tx, now time.Time, a Admission, in KnockRequest) (*AdmissionResult, error) {
	if !strings.HasPrefix(in.Invite, "inv_") {
		return nil, ErrAdmission
	}
	v, err := scanInvite(tx.QueryRowContext(ctx, `SELECT `+inviteColumns+` FROM agent_invites WHERE secret_hash=? AND expires_ms>? AND uses_remaining>0`, tokenHash(in.Invite), now.UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAdmission
	}
	if err != nil {
		return nil, err
	}
	g := v.Grant
	switch {
	case g.ParentCredID != "":
		if in.Sub != "" {
			return nil, ErrDelegatedSub
		}
	case g.Sub != "":
		if in.Sub != "" && g.Sub != in.Sub {
			return nil, ErrAdmission
		}
	default:
		// Only the holder of an open operator invite chooses a name.
		if err := ValidateSub(in.Sub); err != nil {
			return nil, err
		}
		if taken, err := accountName(ctx, tx, in.Sub); err != nil {
			return nil, err
		} else if taken {
			return nil, ErrAdmission
		}
		if taken, err := activeAgentName(ctx, tx, now, in.Sub); err != nil {
			return nil, err
		} else if taken {
			return nil, ErrSubTaken
		}
		g.Sub = in.Sub
	}
	if in.Label != "" {
		g.Label = in.Label
	}
	// The invite fixes the entire grant. A redeemer cannot add authority.
	by := Approver{CredentialID: v.IssuerID, Delegator: g.ParentCredID != ""}
	if by.Delegator {
		by.CredentialID = g.ParentCredID
	}
	if err := a.constrain(ctx, tx, now, by, &g, true, false); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE agent_invites SET uses_remaining=uses_remaining-1 WHERE id=? AND uses_remaining>0`, v.ID)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, ErrAdmission
	}
	token, c, err := mintCredential(ctx, tx, g, now, in.Proof)
	if err != nil {
		return nil, err
	}
	return &AdmissionResult{Credential: c, AccessToken: token}, nil
}

func childCapacity(ctx context.Context, tx *sql.Tx, parent *Credential, now time.Time) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_credentials WHERE parent_cred_id=? AND status='active' AND (expires_ms=0 OR expires_ms>?)`, parent.ID, now.UnixMilli()).Scan(&n); err != nil {
		return err
	}
	if n >= parent.MaxActiveChildren {
		return ErrQuota
	}
	return nil
}

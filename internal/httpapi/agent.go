package httpapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sky-valley/pagelike/internal/authz"
	"github.com/sky-valley/pagelike/internal/engine"
	"github.com/sky-valley/pagelike/internal/errdoc"
	"github.com/sky-valley/pagelike/internal/identity"
)

var agentOrigins = http.NewCrossOriginProtection()

type agentInput struct {
	PublicKey      json.RawMessage `json:"public_key"`
	AuthKind       string          `json:"auth_kind"`
	Sub            string          `json:"sub"`
	RequestedSub   string          `json:"requested_sub"`
	Label          string          `json:"label"`
	Purpose        string          `json:"purpose"`
	Message        string          `json:"message"`
	Invite         string          `json:"invite"`
	Code           string          `json:"user_code"`
	ApprovalDigest string          `json:"approval_digest"`
	Roles          []string        `json:"roles"`
	Resources      []string        `json:"resources"`
	Methods        []string        `json:"methods"`
	TTL            string          `json:"ttl"`
	WorkerTTL      string          `json:"worker_ttl"`
	InviteTTL      string          `json:"invite_ttl"`
	Uses           *int            `json:"uses"`
	Depth          int             `json:"max_depth"`
	Children       int             `json:"max_active_children"`
	Hour           int             `json:"max_invites_hour"`
}

func (v agentInput) publicKey() string {
	var compact string
	if json.Unmarshal(v.PublicKey, &compact) == nil && strings.HasPrefix(compact, "ed25519:") {
		return compact
	}
	return string(v.PublicKey)
}

func readAgentInput(w http.ResponseWriter, r *http.Request) (agentInput, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		return agentInput{}, errdoc.New(413, "TooLarge", "agent body limit is 4096 bytes")
	}
	return decodeAgentInput(r, data)
}

func decodeAgentInput(r *http.Request, data []byte) (agentInput, error) {
	var v agentInput
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch media {
	case "application/json", "application/ld+json":
		d := json.NewDecoder(bytes.NewReader(data))
		d.DisallowUnknownFields()
		if d.Decode(&v) != nil || d.Decode(new(any)) != io.EOF {
			return v, identity.ErrGrant
		}
	case "application/x-www-form-urlencoded":
		form, err := url.ParseQuery(string(data))
		if err != nil {
			return v, identity.ErrGrant
		}
		v.Sub, v.RequestedSub, v.Label, v.Purpose, v.Message = form.Get("sub"), form.Get("requested_sub"), form.Get("label"), form.Get("purpose"), form.Get("message")
		v.Invite, v.Code = form.Get("invite"), form.Get("user_code")
		v.ApprovalDigest = form.Get("approval_digest")
		if form.Has("continuation_token") {
			return v, identity.ErrGrant
		}
		v.AuthKind = form.Get("auth_kind")
		if form.Has("public_key") {
			if len(form["public_key"]) != 1 {
				return v, identity.ErrGrant
			}
			v.PublicKey = json.RawMessage(form.Get("public_key"))
		}
		v.TTL, v.WorkerTTL, v.InviteTTL = form.Get("ttl"), form.Get("worker_ttl"), form.Get("invite_ttl")
		for key, dest := range map[string]*[]string{"roles": &v.Roles, "resources": &v.Resources, "methods": &v.Methods} {
			for _, list := range form[key] {
				for _, field := range strings.Split(list, ",") {
					*dest = append(*dest, strings.TrimSpace(field))
				}
			}
		}
		if form.Has("uses") {
			v.Uses = new(int)
		}
		for key, dest := range map[string]*int{"max_depth": &v.Depth, "max_active_children": &v.Children, "max_invites_hour": &v.Hour, "uses": v.Uses} {
			if form.Has(key) {
				*dest, err = strconv.Atoi(form.Get(key))
				if err != nil {
					return v, identity.ErrGrant
				}
			}
		}
	default:
		return v, errdoc.New(415, "UnsupportedMediaType", "expected JSON or a URL-encoded form")
	}
	if v.Sub != "" && v.RequestedSub != "" && v.Sub != v.RequestedSub {
		return v, identity.ErrInvalidSub
	}
	if v.Sub == "" {
		v.Sub = v.RequestedSub
	}
	if v.Message == "" {
		v.Message = v.Purpose
	}
	for _, list := range [][]string{v.Roles, v.Resources, v.Methods} {
		for _, field := range list {
			if strings.TrimSpace(field) == "" {
				return v, identity.ErrGrant
			}
		}
	}
	return v, nil
}

func durationInput(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Millisecond {
		return 0, identity.ErrGrant
	}
	return d, nil
}

func (v agentInput) grant() (identity.CredentialOptions, error) {
	ttl, err := durationInput(v.TTL)
	return identity.CredentialOptions{Sub: v.Sub, Label: v.Label, Roles: v.Roles, Resources: v.Resources, Methods: v.Methods, TTL: ttl,
		DepthRemaining: v.Depth, MaxActiveChildren: v.Children, MaxInvitesHour: v.Hour}, err
}

func (p *Public) agentAPI(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	if err := p.agentRequest(w, r, rc); err != nil {
		p.agentError(w, r, rc, err)
	}
}

func (p *Public) agentError(w http.ResponseWriter, r *http.Request, rc *reqCtx, err error) {
	var e *errdoc.Error
	switch {
	case errors.As(err, &e):
	case errors.Is(err, sql.ErrNoRows):
		e = errdoc.New(404, "NotFound", "unknown agent resource")
	case errors.Is(err, identity.ErrInvalidCredentials):
		e = engine.Denied(nil, r.URL.Path)
		e.Message = "invalid or missing credentials"
	case errors.Is(err, identity.ErrAdmission), errors.Is(err, identity.ErrCode):
		e = errdoc.Denied(true, r.URL.Path)
		e.Message = "request denied or invalid pairing code"
	case errors.Is(err, identity.ErrTooManyPending), errors.Is(err, identity.ErrQuota):
		w.Header().Set("Retry-After", "60")
		e = errdoc.New(429, "TooManyRequests", "agent rate, pending-knock, or delegation quota reached; retry after Retry-After")
	case errors.Is(err, identity.ErrDigest):
		e = errdoc.New(409, "Conflict", "approval_digest missing or does not match the current pending knock; refetch /-pagelike/agent/knocks and retry")
	case errors.Is(err, identity.ErrConflict):
		e = errdoc.New(409, "Conflict", "signing key is already registered")
	case errors.Is(err, identity.ErrSubTaken):
		e = errdoc.New(409, "Conflict", "that sub is held by an existing account or active agent credential, and its holder would match every rule that names it; choose another sub, or as an operator approve with this sub explicitly to allow it")
	case errors.Is(err, identity.ErrDelegatedSub):
		e = errdoc.New(400, "InvalidGrant", "%s", identity.ErrDelegatedSub.Error())
	case errors.Is(err, identity.ErrGone):
		e = errdoc.New(410, "Gone", "knock has expired or was already claimed")
	case errors.Is(err, identity.ErrVersion):
		e = errdoc.Precondition(errdoc.PreconditionETag)
		e.Message = "If-Match ETag missing or stale; refetch the knock and retry"
		e.WithHeader("ETag", w.Header().Get("ETag"))
	case errors.Is(err, identity.ErrInvalidSub):
		e = errdoc.New(400, "InvalidGrant", "invalid or missing sub; use 1-64 characters [A-Za-z0-9._-] starting alphanumeric, or pass a bound invite")
	case errors.Is(err, identity.ErrGrant):
		e = errdoc.New(400, "InvalidGrant", "invalid request body, field, lifetime, or grant exceeding allowed scope")
	default:
		p.fail(w, r, rc, err)
		return
	}
	if media := agentJSON(r); media != "" {
		w.Header().Set("Content-Type", media)
		w.WriteHeader(e.Status)
		if r.Method != http.MethodHead {
			json.NewEncoder(w).Encode(map[string]string{"error": e.Kind, "error_description": e.Message})
		}
		return
	}
	p.fail(w, r, rc, e)
}

func (p *Public) agentRequest(w http.ResponseWriter, r *http.Request, rc *reqCtx) error {
	ctx, u, pr := r.Context(), rc.site.Users, rc.principal
	route := strings.Split(strings.TrimPrefix(r.URL.Path, agentPath), "/")
	a, err := rc.site.Settings().AgentAuth.Admission()
	if err != nil {
		return err
	}
	a.GlobCovers = authz.GlobCovers
	if route[0] == "knock" {
		return p.knockRequest(w, r, rc, route, a)
	}
	if pr == nil || !pr.Authenticated {
		return identity.ErrInvalidCredentials
	}
	if agentOrigins.Check(r) != nil {
		return identity.ErrAdmission
	}
	by := identity.Approver{Sub: pr.Sub, CredentialID: pr.CredentialID}
	var self *identity.Credential
	if by.CredentialID != "" {
		self, err = u.GetCredential(ctx, by.CredentialID)
		if err != nil || !u.CredentialActive(ctx, by.CredentialID) {
			return identity.ErrInvalidCredentials
		}
		by.Delegator = self.DepthRemaining > 0
	}
	snap, err := rc.site.Index(ctx)
	if err != nil {
		return err
	}
	explicit := snap.Policy.DecideScoped(p.authzReq(r, rc, r.Method, r.URL.Path), "/-pagelike/")
	operator := explicit && (self == nil || self.ParentCredID == "")
	switch {
	case len(route) == 1 && route[0] == "knocks" && r.Method == "GET" && operator:
		ks, err := u.ListKnocks(ctx)
		if err != nil {
			return err
		}
		items := make([]agentItem, 0, len(ks))
		for i := range ks {
			items = append(items, reviewItem(&ks[i]))
		}
		writeAgent(w, r, 200, "AgentKnock", true, items...)
	case len(route) == 3 && route[0] == "knocks" && r.Method == "POST" && (operator || explicit && by.Delegator && route[2] == "approve"):
		return decideAgentKnock(w, r, rc, route, by, a)
	case len(route) == 1 && route[0] == "invites" && r.Method == "POST" && (operator || by.Delegator):
		return issueAgentInvite(w, r, rc, by, a)
	case route[0] == "credentials":
		return agentCredentials(w, r, rc, route, by, operator)
	default:
		return identity.ErrAdmission
	}
	return nil
}

const knockMethodHint = "use POST /-pagelike/agent/knock with JSON or form fields: sub, label, purpose, optional invite, roles, resources, methods, or public_key with an RFC 9421 self-signature; for delegated invites omit sub and use label (send Accept: application/json for JSON responses)"

func (p *Public) knockRequest(w http.ResponseWriter, r *http.Request, rc *reqCtx, route []string, a identity.Admission) error {
	ctx, u := r.Context(), rc.site.Users
	switch {
	case len(route) == 1 && r.Method == "POST":
		if a.Mode == "closed" {
			return identity.ErrAdmission
		}
		var in agentInput
		if rc.signedInput != nil {
			in = *rc.signedInput
			if in.AuthKind != "" && in.AuthKind != "http-sig" {
				return identity.ErrGrant
			}
		} else {
			var err error
			in, err = readAgentInput(w, r)
			if err != nil {
				return err
			}
			if in.PublicKey != nil || in.AuthKind != "" && in.AuthKind != "bearer" {
				return identity.ErrInvalidCredentials
			}
			if !a.AllowBearerKnock {
				return identity.ErrAdmission
			}
		}
		if in.Invite == "" && !rc.site.KnockThrottle.Take(p.clientAddr(r)) {
			return identity.ErrQuota
		}
		result, err := u.CreateKnock(ctx, a, identity.KnockRequest{Proof: rc.proof, Sub: in.Sub, Label: in.Label, Message: in.Message, Invite: in.Invite, Roles: in.Roles, Methods: in.Methods, Resources: in.Resources})
		if err != nil {
			return err
		}
		if c := result.Credential; c != nil {
			w.Header().Set("Location", agentPath+"credentials/"+c.ID)
			w.Header().Set("ETag", strconv.Quote(c.ID))
			writeAgent(w, r, 201, "AgentCredential", false, credentialItem(c, result.AccessToken))
		} else {
			k := result.Knock
			w.Header().Set("Location", knockPath+"/"+k.ID)
			w.Header().Set("ETag", knockTag(k))
			w.Header().Set("Retry-After", "5")
			item := knockItem(k)
			item["user_code"] = result.UserCode
			if result.ContinuationToken != "" {
				item["continuation_token"] = result.ContinuationToken
			}
			writeAgent(w, r, 202, "AgentKnock", false, item)
		}
		return nil
	case len(route) == 1:
		w.Header().Set("Allow", http.MethodPost)
		return errdoc.New(http.StatusMethodNotAllowed, "MethodNotAllowed", knockMethodHint)
	case len(route) == 2 && r.Method == "GET":
		var result *identity.AdmissionResult
		var err error
		switch {
		case rc.proof != nil:
			result, err = u.PollSignedKnock(ctx, route[1], rc.proof)
		case rc.continuation != "":
			result, err = u.PollKnock(ctx, route[1], rc.continuation)
		default:
			return identity.ErrInvalidCredentials
		}
		if err != nil {
			return err
		}
		w.Header().Set("ETag", knockTag(result.Knock))
		if c := result.Credential; c != nil {
			item := credentialItem(c, result.AccessToken)
			item["status"], item["credential_id"] = "approved", c.ID
			writeAgent(w, r, 200, "AgentCredential", false, item)
		} else {
			w.Header().Set("Retry-After", "5")
			writeAgent(w, r, 202, "AgentKnock", false, knockItem(result.Knock))
		}
		return nil
	default:
		return sql.ErrNoRows
	}
}

func decideAgentKnock(w http.ResponseWriter, r *http.Request, rc *reqCtx, route []string, by identity.Approver, a identity.Admission) error {
	ctx, u := r.Context(), rc.site.Users
	k, err := u.GetKnock(ctx, route[1])
	if err != nil {
		return err
	}
	w.Header().Set("ETag", knockTag(k))
	if len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") != knockTag(k) {
		return identity.ErrVersion
	}
	switch route[2] {
	case "approve":
		in, err := readAgentInput(w, r)
		if err != nil {
			return err
		}
		g, err := in.grant()
		if err != nil {
			return err
		}
		key := by.Sub
		if !rc.site.CodeThrottle.Take(key) {
			return identity.ErrQuota
		}
		k, err = u.ApproveKnock(ctx, k.ID, k.Version, in.Code, in.ApprovalDigest, by, a, g)
		if err == nil {
			rc.site.CodeThrottle.Reset(key)
		}
		if err != nil {
			return refreshVersion(w, r, rc, route[1], err)
		}
	case "deny":
		k, err = u.DenyKnock(ctx, k.ID, k.Version, by)
		if err != nil {
			return refreshVersion(w, r, rc, route[1], err)
		}
	default:
		return sql.ErrNoRows
	}
	w.Header().Set("ETag", knockTag(k))
	writeAgent(w, r, 200, "AgentKnock", false, reviewItem(k))
	return nil
}

const inviteGrantHint = "invalid invite request; accepted fields: sub, requested_sub, roles, resources, methods, ttl, worker_ttl, invite_ttl, uses, max_depth, max_active_children, max_invites_hour, label; delegators omit sub and use label (grants cannot exceed caller scope or TTL limits)"

func inviteGrantErr(err error) error {
	if errors.Is(err, identity.ErrGrant) {
		return errdoc.New(400, "InvalidGrant", inviteGrantHint)
	}
	return err
}

func issueAgentInvite(w http.ResponseWriter, r *http.Request, rc *reqCtx, by identity.Approver, a identity.Admission) error {
	ctx, u := r.Context(), rc.site.Users
	in, err := readAgentInput(w, r)
	if err != nil {
		return inviteGrantErr(err)
	}
	if in.WorkerTTL != "" {
		if in.InviteTTL == "" {
			in.InviteTTL = in.TTL
		}
		in.TTL = in.WorkerTTL
	}
	grant, err := in.grant()
	if err != nil {
		return inviteGrantErr(err)
	}
	ttl, err := durationInput(in.InviteTTL)
	if err != nil {
		return inviteGrantErr(err)
	}
	uses := 1
	if in.Uses != nil {
		uses = *in.Uses
		if uses < 1 {
			return inviteGrantErr(identity.ErrGrant)
		}
	}
	v, token, err := u.CreateInvite(ctx, a, by, grant, uses, ttl)
	if err != nil {
		return inviteGrantErr(err)
	}
	item := grantItem(v.Grant)
	item["id"], item["invite_token"], item["expires_at"], item["uses_remaining"] = v.ID, token, agentTime(v.ExpiresMS), v.UsesRemaining
	writeAgent(w, r, 201, "AgentInvite", false, item)
	return nil
}

func refreshVersion(w http.ResponseWriter, r *http.Request, rc *reqCtx, id string, err error) error {
	if errors.Is(err, identity.ErrVersion) {
		if k, e := rc.site.Users.GetKnock(r.Context(), id); e == nil {
			w.Header().Set("ETag", knockTag(k))
		}
	}
	return err
}

func agentCredentials(w http.ResponseWriter, r *http.Request, rc *reqCtx, route []string, by identity.Approver, operator bool) error {
	ctx, u := r.Context(), rc.site.Users
	if len(route) == 2 && r.Method == "DELETE" {
		var cascade *bool
		if vals, ok := r.URL.Query()["cascade"]; ok {
			if len(vals) != 1 || vals[0] != "true" && vals[0] != "false" {
				return identity.ErrGrant
			}
			value := vals[0] == "true"
			cascade = &value
		}
		if err := u.RevokeManaged(ctx, route[1], by, operator, cascade); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	}
	if len(route) != 1 || r.Method != "GET" {
		return sql.ErrNoRows
	}
	var cs []identity.Credential
	var err error
	onlySelf := r.URL.Query().Get("self") == "1"
	if operator && !onlySelf {
		cs, err = u.ListCredentials(ctx)
	} else {
		cs, err = u.CredentialTree(ctx, by.CredentialID, by.Delegator && !onlySelf)
	}
	if err != nil {
		return err
	}
	items := make([]agentItem, 0, len(cs))
	for i := range cs {
		items = append(items, credentialItem(&cs[i], ""))
	}
	writeAgent(w, r, 200, "AgentCredential", true, items...)
	return nil
}

type agentItem map[string]any

func knockTag(k *identity.Knock) string { return fmt.Sprintf(`"%s-%d"`, k.ID, k.Version) }
func agentTime(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

func grantItem(g identity.CredentialOptions) agentItem {
	return agentItem{"sub": g.Sub, "label": g.Label, "roles": g.Roles, "resources": g.Resources, "methods": g.Methods,
		"sponsor": g.Sponsor, "delegated_by": g.DelegatedBy, "parent_cred_id": g.ParentCredID, "depth_remaining": g.DepthRemaining,
		"max_active_children": g.MaxActiveChildren, "max_invites_hour": g.MaxInvitesHour, "worker_ttl": g.TTL.String()}
}

func knockItem(k *identity.Knock) agentItem {
	v := grantItem(k.Grant)
	v["approval_digest"] = k.ApprovalDigest()
	v["auth_kind"] = k.AuthKind
	if k.KeyID != "" {
		v["key_id"], v["public_jwk"] = k.KeyID, json.RawMessage(k.PublicJWK)
	}
	v["id"], v["status"], v["purpose"], v["etag"], v["version"] = k.ID, k.Status, k.Message, knockTag(k), k.Version
	v["created_at"], v["expires_at"], v["decided_by"] = agentTime(k.CreatedMS), agentTime(k.ExpiresMS), k.DecidedBy
	if k.CredentialID != "" {
		v["credential_id"] = k.CredentialID
	}
	return v
}

// reviewItem is a knock as its reviewer reads it, with what they must not
// miss: empty lists ask for no limit, and an existing account or active agent
// credential's name asks to match every rule that names it. The requester's
// own view (knockItem) says none of these, so a knock cannot be used to ask
// which names are taken.
func reviewItem(k *identity.Knock) agentItem {
	v := knockItem(k)
	v["unrestricted"], v["sub_is_account"], v["sub_is_agent"] = k.Grant.Unrestricted(), k.AccountName, k.AgentName
	return v
}

func credentialItem(c *identity.Credential, token string) agentItem {
	v := agentItem{"id": c.ID, "sub": c.Sub, "label": c.Label, "auth_kind": c.AuthKind, "status": c.Status, "roles": c.Roles, "resources": c.Resources,
		"methods": c.Methods, "depth_remaining": c.DepthRemaining, "parent_cred_id": c.ParentCredID, "sponsor": c.Sponsor, "delegated_by": c.DelegatedBy,
		"max_active_children": c.MaxActiveChildren, "max_invites_hour": c.MaxInvitesHour, "created_at": agentTime(c.CreatedMS), "expires_at": agentTime(c.ExpiresMS)}
	if c.KeyID != "" {
		v["key_id"], v["public_jwk"] = c.KeyID, json.RawMessage(c.PublicJWK)
	}
	if token != "" {
		v["access_token"] = token
	}
	return v
}

func agentJSON(r *http.Request) string {
	accept := r.Header.Get("Accept")
	for _, mt := range []string{"application/json", "application/ld+json"} {
		if engine.AcceptQuality(accept, mt, true) > 0 {
			return mt
		}
	}
	return ""
}

// Only explicitly projected fields reach either representation. Pairing
// codes and one-time secrets are attached only at the point of issuance.
func writeAgent(w http.ResponseWriter, r *http.Request, status int, kind string, list bool, items ...agentItem) {
	if media := agentJSON(r); media != "" {
		w.Header().Set("Content-Type", media)
		w.WriteHeader(status)
		if list {
			json.NewEncoder(w).Encode(items)
		} else {
			json.NewEncoder(w).Encode(items[0])
		}
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	esc := html.EscapeString
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>%s</title></head><body>`, esc(kind))
	for _, item := range items {
		fmt.Fprintf(w, `<article itemscope itemtype="https://pagelove.org/%s"><dl>`, esc(kind))
		for _, key := range slices.Sorted(maps.Keys(item)) {
			trust := ""
			if key == "purpose" || key == "label" || key == "roles" || key == "resources" || key == "methods" {
				trust = ` data-trust="untrusted"`
			}
			values, ok := item[key].([]string)
			if !ok {
				if raw, ok := item[key].(json.RawMessage); ok {
					values = []string{string(raw)}
				} else {
					values = []string{fmt.Sprint(item[key])}
				}
			}
			for _, v := range values {
				fmt.Fprintf(w, `<dt>%s</dt><dd itemprop="%s"%s>%s</dd>`, esc(key), esc(key), trust, esc(v))
			}
		}
		io.WriteString(w, "</dl></article>")
	}
	io.WriteString(w, "</body></html>")
}

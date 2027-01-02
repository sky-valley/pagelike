package httpapi

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/sky-valley/pagelike/internal/engine"
	"github.com/sky-valley/pagelike/internal/errdoc"
	"github.com/sky-valley/pagelike/internal/identity"
)

// signedRequest reports whether a request claims to be an agent of this
// site's: its Signature-Input names pagelike's own tag. Only that commits a
// request to verification, which then refuses anything short of a valid
// signature by a pinned key. Any other signature is not for pagelike to
// judge. Web Bot Auth visitors sign ordinary reads with tag "web-bot-auth"
// and a Signature-Agent, and an origin that does not verify them leaves the
// request as it would be unsigned (draft-ietf-webbotauth-httpsig-protocol-01
// §5.4, appendix C.10): such a visitor is whoever its cookie says, or
// nobody, and its headers reach the site's own code unchanged. A managed
// host has no agents, so nothing there is signed for pagelike.
func (p *Public) signedRequest(h http.Header) bool {
	if p.ResolvePrincipal != nil {
		return false
	}
	for _, v := range h.Values("Signature-Input") {
		if strings.Contains(v, `tag="`+identity.SignatureTag+`"`) {
			return true
		}
	}
	return false
}

// Self-registration is the only request whose verification key is in the
// body. It can never confer a principal or reach application dispatch.
func (p *Public) signedPrincipal(w http.ResponseWriter, r *http.Request, rc *reqCtx) (*identity.Principal, error) {
	if p.ResolvePrincipal != nil {
		return nil, identity.ErrInvalidCredentials
	}
	sig, err := identity.ParseSignature(r, p.TrustProxy, time.Now())
	if err != nil {
		return nil, err
	}
	r.Header = r.Header.Clone()
	r.Header.Del("Signature")
	r.Header.Del("Signature-Input")
	u, ctx := rc.site.Users, r.Context()
	if r.Method == "POST" && r.URL.Path == knockPath {
		data, err := engine.ReadBody(w, r, 4096)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		if !sig.MatchesBody(sum[:], int64(len(data))) {
			return nil, identity.ErrInvalidCredentials
		}
		in, err := decodeAgentInput(r, data)
		if err != nil {
			return nil, err
		}
		if sig.VerifyKey(in.publicKey()) != nil {
			return nil, identity.ErrInvalidCredentials
		}
		rc.proof, err = sig.VerifyBody(sum[:], int64(len(data)))
		rc.signedInput = &in
		return identity.Anonymous(""), err
	}
	var poll string
	if r.Method == "GET" && strings.HasPrefix(r.URL.Path, knockPath+"/") {
		poll = strings.TrimPrefix(r.URL.Path, knockPath+"/")
		if poll == "" || strings.Contains(poll, "/") {
			return nil, identity.ErrInvalidCredentials
		}
	}
	if err := u.VerifyPinned(ctx, sig, poll); err != nil {
		return nil, err
	}
	limit := rc.site.Settings().MaxBodyBytes
	if r.URL.Path == knockPath {
		limit = 4096
	}
	sum, n, err := bufferSignedBody(w, r, limit)
	if err != nil {
		return nil, err
	}
	proof, err := sig.VerifyBody(sum, n)
	if err != nil {
		return nil, err
	}
	if poll != "" {
		rc.proof = proof
		return identity.Anonymous(""), nil
	}
	return u.ResolveSignature(ctx, proof)
}

// Hash once while buffering. The server owns the incoming body. Serve
// closes the replacement (including any spool file) on every return path.
func bufferSignedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, int64, error) {
	if r.Body == nil || r.Body == http.NoBody {
		if r.ContentLength > 0 {
			return nil, 0, identity.ErrInvalidCredentials
		}
		empty := sha256.Sum256(nil)
		return empty[:], 0, nil
	}
	if r.ContentLength > limit {
		return nil, 0, errdoc.New(413, "ContentTooLarge", "signed body exceeds site limit")
	}
	h := sha256.New()
	src := io.TeeReader(http.MaxBytesReader(w, r.Body, limit), h)
	const threshold = 1 << 20
	var buf bytes.Buffer
	// Hide Buffer.ReadFrom so a full buffer doesn't double in size for an EOF check.
	n, err := io.Copy(struct{ io.Writer }{&buf}, io.LimitReader(src, threshold))
	var extra [1]byte
	if err == nil && n == threshold {
		_, err = io.ReadFull(src, extra[:])
	}
	if err == io.EOF || err == nil && n < threshold {
		r.Body = io.NopCloser(&buf)
		return h.Sum(nil), n, nil
	}
	if err == nil {
		f, e := os.CreateTemp("", "pagelike-body-*")
		if e != nil {
			return nil, 0, e
		}
		spool := &signedSpool{File: f}
		// Unlink immediately where supported, including on client disconnect.
		// Platforms that disallow unlinking open files remove it on Close.
		if os.Remove(f.Name()) != nil {
			spool.remove = true
		}
		if _, err = buf.WriteTo(f); err == nil {
			var tail int64
			tail, err = io.Copy(f, io.MultiReader(bytes.NewReader(extra[:]), src))
			n += tail
		}
		if err == nil {
			_, err = f.Seek(0, io.SeekStart)
		}
		if err == nil {
			r.Body = spool
			return h.Sum(nil), n, nil
		}
		spool.Close()
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, 0, errdoc.New(413, "ContentTooLarge", "signed body exceeds site limit")
	}
	return nil, 0, identity.ErrInvalidCredentials
}

type signedSpool struct {
	*os.File
	remove bool
}

func (s *signedSpool) Close() error {
	err := s.File.Close()
	if s.remove {
		return errors.Join(err, os.Remove(s.Name()))
	}
	return err
}

# Changelog

## v0.9.0 — 2027-01-02

Added:

- Agents can sign in to a self-hosted site on its public plane, as
  themselves and not as a person's browser. This is a pagelike extension,
  not PageLove's, and it is off until a site uses it
  ([agent admission](docs/spec/permissions-identity.md#agent-admission)).
  - `pagelike token create --site NAME --sub SUB` gives an agent a bearer
    credential (`agt_…`) that can be held to roles, resource globs, methods
    and a lifetime, and `token list` and `token revoke` manage them. Only a
    hash of the token is stored.
  - An agent without a credential can ask for one (a knock). With
    `pagelike agent config --site NAME --knock-mode open`, or `invite-only`,
    it posts to `/-pagelike/agent/knock` and gets a pairing code; an operator
    reviews the request (`pagelike knock list`, or the site's own
    `/-pagelike/agent/knocks` for whoever the rules allow there) and approves
    or denies it. Approval needs the pairing code and the reviewed request's
    `approval_digest` (`--digest`).
  - A credential that may delegate issues invites within its own roles,
    resources, methods, depth and hourly limits. Revoking it revokes what it
    issued.
  - An agent can hold an Ed25519 key in place of a bearer token and sign
    each request (RFC 9421, tag `pagelike-agent-auth`). `pagelike agent
    keygen` makes the key and `pagelike agent sign` prints the headers for a
    request. Only the public key is stored.
  - A site that has agent sign-in says so where agents look: its 401 carries
    a Bearer and a Signature challenge, and
    `/.well-known/oauth-protected-resource` describes it (RFC 9728).
  - `/-pagelike/whoami` answers a credential with its `cred_id`, `label`,
    `sponsor` and `delegated_by` beside the subject and roles.

Changed:

- Nothing changes for a site that does not use agent sign-in, or for any
  site of `pagelike host`. A site has agent sign-in once its knock mode is
  not `closed` or it holds an agent credential. Until then its 401 is the
  one it always sent, `/.well-known/oauth-protected-resource` is an ordinary
  path of the site, and its database has no agent tables.
- Only pagelike's own credentials are taken for an agent's: `agt_`, `kct_`
  and `inv_` bearers and signatures tagged `pagelike-agent-auth`. A request
  that shows one is that agent's alone: no cookie beside it is used, and its
  answer is `private, no-store` and sets none. An application's own
  `Authorization` header and other signatures (Web Bot Auth) are answered as
  before, and a person signed in by cookie stays signed in.
- An authoring key (`pk_…`) sent to the public plane is no longer shown to
  the site's own code (templates, composition and Triggers), which v0.8.0
  did. Other `Authorization` values on the same request are kept.
- A requester does not get a name that is already somebody's by asking for
  it. Approving a knock as asked for the name of a local account or of an
  active agent credential is refused (409) unless the operator names the
  `sub` themselves (`--sub`), and an open invite refuses such a name. The
  reviewer's view says `sub_is_account`, `sub_is_agent` and `unrestricted`
  (a request with no roles, resources or methods asks for everything the
  site's rules give its name).
- A credential issued by another credential gets a subject the server
  assigns, `ag_<id>`, so a delegating agent cannot name a child after a
  subject the rules reserve. Use `label` for a display name and roles for
  access. `ag_` is reserved, in any letter case: an existing local account
  or identity link named `ag_…` can no longer be updated.

## v0.8.0 — 2027-01-02

Added:

- `pagelike import --site NAME --in DIR --raw [--create]` loads a plain
  directory of HTML, CSS, JavaScript and other files into an empty site, with
  no `pagelike-export.json` and no running server. Every file is stored as a
  WebDAV `PUT` of it would be, with the same type, stored form and tag, and is
  both the live document and the authored baseline. Dotfiles and dot
  directories (`.git`) are skipped, and a symbolic link inside the directory
  is refused. An import with `--create` that fails removes the site it
  created, with or without `--raw`.

Changed:

- Over plain HTTP a site's session cookie is `pagelike_session` without
  `Secure`, on `localhost` and `*.localhost` too. There it was `__Host-session`
  with `Secure`, which a browser sends back to `http://*.localhost` and curl,
  Go's cookie jar and Python's `requests` do not (RFC 6265 §5.4), so their
  every request after a sign-in was a stranger's. A site with
  `--cookies partitioned` keeps the `Secure` cookie on localhost, since
  `SameSite=None` needs it and a site framed by another site cannot sign
  anyone in without it. A site reads the cookie it writes before any other,
  so a `__Host-session` cookie a browser still holds from before does not
  hide a new sign-in. HTTPS, and a managed host, are unchanged
  ([identity](docs/identity.md)).
- A processor that replaces the body of a `4xx` response that stays `4xx`
  keeps the response's `ETag` and `Content-Range`. They were removed with
  every replaced body, which is right for a `2xx` (they described the bytes
  replaced) and wrong for a `412`, whose `ETag` is the stored target's and is
  what a client retries its conditional write with, and for a `416`. A body
  replaced on any other response, or on one a processor moves into or out of
  `4xx`, still loses both ([R-REACT-44](docs/spec/reacting.md)).
- In Sessel, a selector run on the top of a tree the program built matches
  that element too, as on PageLove: `Document.parse("<li>x</li>").${ li }`
  holds the `li`, where it held nothing. So do `Element.fromString`, `new`
  and `.clone()`, a list of such elements, and such an element as a `from`
  source; `:root` matches it. Nothing read from storage changes: a stored
  document, a queried element and what a selector found are searched below
  themselves only, as before. A program that wrapped its input to reach the
  top element (`Document.parse("<div>" + body + "</div>")`) reads the same
  as before, at the cost in operations it had before, and still needs the
  wrapper to count how many elements it was given
  ([R-SESSEL-211](docs/spec/sessel.md), LO-17).

## v0.7.0 — 2026-12-29

Fixed:

- Markup with a NUL in a tag name (`<li\0 id=x>`) is read as the HTML
  Standard reads it, the NUL as U+FFFD. A write of a tag that was nothing
  but such a name (`<a\0>`) answered 500, and a longer one stored its
  attributes wrongly, the first letters of the first one lost. A managed
  host refuses a participant's element of such a name with 422, like any
  other it will not store.
- A write that panics is rolled back as it fails. It was rolled back only
  once its context ended, which for a request is at once, and for a write
  under a longer context left the site refusing writes until then.

Changed:

- A managed host admits 1,000 event streams at once, where it admitted 64,
  and `PAGELIKE_MAX_STREAMS` sets another limit. Whatever proxies the host
  needs room for as many connections ([hosting](docs/hosting.md)).
- A managed host remembers the identity authority's acceptance of a session
  for less than a minute, and no longer asks about it on every request, every
  second of an open stream and every event delivered to one. A logout or a
  revocation at the authority now ends participation within 60 seconds, where
  it was at the next request, and a participant accepted within the last
  minute can write through an authority outage until that minute is over
  ([0008](docs/decisions/0008-an-accepted-session-is-trusted-for-a-minute.md)).
- A selector write parses its document twice, once as it was stored and once
  as it is stored now. It parsed the document five times, and six on a managed
  host: again for the tag a precondition is checked against, for the response,
  for the check of what a participant may store, and for the index the next
  request reads. A write to a long document takes under half the time it took,
  and what it answers is unchanged
  ([performance](docs/compat/performance.md)).
- Built with Go 1.27.5, with golang.org/x/net 0.64.0 and golang.org/x/crypto
  0.60.0. Go 1.27.5 fixes six vulnerabilities in the standard library code
  pagelike calls (GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049,
  GO-2026-7051 and GO-2026-7052); `govulncheck` finds none left. No source
  changed for it.

## v0.6.0 — 2026-12-21

Fixed:

- `pagelike backup` is the online snapshot it was documented to be. It
  opened each site as the runtime does, which removes every stored upload no
  committed document names, so run beside a serving runtime it could delete
  an upload that was still being saved. It now only reads: each site is
  copied in one read transaction with the blobs that copy names, and nothing
  in the data directory is written. A runtime no longer has to be stopped to
  be backed up ([0007](docs/decisions/0007-a-backup-only-reads.md)).

Changed:

- `serve` and `host` remove uploads no document has named for an hour, once
  a minute. Before, they were removed only when a site was next opened, so a
  runtime that kept running kept them.
- A backup names on standard error any upload a document refers to that is
  not on disk, and carries on. A site deleted while the backup runs is left
  out of it.

## v0.5.1 — 2026-12-12

Fixed:

- A document deleted and created again is read afresh. A hosted site kept
  enforcing its previous version's rules, Triggers and schemas after a new
  version was installed, until the process restarted.

## v0.5.0 — 2026-11-30

New:

- `site set NAME --frame-ancestors LIST|none|any` (and `serve
  --frame-ancestors` for the whole instance) sends a `frame-ancestors`
  policy on every public-plane response. Pages stay frameable by default.
- Participants' JPEG, PNG and WebP uploads are stored without EXIF, XMP,
  IPTC or text metadata, often a phone's GPS position, and without being
  re-encoded: pixels, ICC profiles and orientation are kept. Authored files
  are untouched; `site set NAME --image-metadata keep` turns it off. A photo
  too damaged to strip is refused (422).
- A tutorial for server-side work with secrets: the request is an element
  of the page, and a worker answers it in place
  (`/build/requests-are-data/`).
- The release acceptance suite runs in CI on every pull request.

Compatibility (live PageLove, 2026-11-29, LO-16):

- iframe, noembed, noframes and plaintext hold markup, not raw text.
- Pages with a resource binding or a paginator are `Cache-Control: private`.
- A paginated element keeps its text in place and the page's items follow it.
- `json: n` puts one element per line for any n, 0 included, and a string
  indent is a filter error. `json` with no argument stays compact.
- `sort` returns a single value unchanged.
- Legacy `GroupMembership` items stay ignored; the apps spec now agrees.

Known limits: the acceptance scenario ACC-RC-6 still reads the 2026-09-28
composite-uniqueness recipe and fails against the 2026-11-23 unique-group
meaning (as on v0.4.1).

Internal: the HTML source-splicing code left from the HTML5 model is gone.

## v0.4.1 — 2026-11-25

Fixes:

- A Trigger's checks hold under simultaneous writes. Public writes on a site
  with Triggers now take turns from the trigger phase through the write, so
  a Trigger always reads the writes it raced with. Six simultaneous POSTs
  against a Trigger quota of two used to store four.

## v0.4.0 — 2026-11-23

Server-sent events (docs snapshot 2026-11-23):

- Every mutation event names who made the change (`actor`: kind and
  sign-in id, never an email or a name).
- A page's stream carries the events of the documents its composition
  reads, through nested includes, stamps and bindings, and replays them
  after `Last-Event-ID`. A source's events need a rule granting its read;
  default GET is not enough.
- A write through a composed page is announced as the origin document's
  event.
- Writes made by triggers, processors and methods are streamed, naming the
  requester.

Schemas (docs snapshot 2026-11-23):

- A `unique` group is one shared set of values across its properties, not
  a tuple; a value twice on one item is refused; subtypes share their
  ancestor's scope; a conflict on another page no longer names the page.
- An item whose `itemtype` names several types is governed by every one
  that has a schema; the first type wins where one answer is needed, and
  two schemas typing one property incompatibly refuse the item.
- Elements an item names through `itemref` are its properties when it is
  validated.
- `@key` needs a declared cardinality of `1..1`.
- A Sessel `@validate` accepts only with the Boolean `true`. A property's
  validators at every level of the inheritance chain run.
- A validator at either level may throw an HTTPResponse with a status of
  400 to 599; any other status is the ordinary 422. The same holds for a
  `@write`: a thrown 200 used to be answered as a success.
- A schema-level JavaScript `@validate` gets the item as an object of its
  properties, not its HTML.

Server JavaScript (docs snapshot 2026-11-23):

- `btoa` and `atob` are available.
- `querySelector` and `querySelectorAll` on an element or a fragment
  search only its descendants, with `:scope` the element, as in a browser;
  they used to scan the whole document. `getElementById` is on Document
  only.
- `element.microdata()` returns the first microdata item at or under an
  element as a plain object.
- `closest` and `matches` take `:scope` as the element they are called on,
  and a child of a document fragment is no longer `:root`.
- `NodeList` has `keys()`, `values()` and `entries()`.
- `crypto.subtle.importKey` and `crypto.subtle.verify` check a signature
  made elsewhere with an ECDSA (P-256, P-384), RSA or Ed25519 public key,
  for passkeys and signed webhooks.
- Server JavaScript has the `Temporal` global: the eight types and
  `Temporal.Now`, on the date engine Sessel uses. A temporal value crosses
  between Sessel and JavaScript as the matching type, and a returned `Date`
  is stored as the instant it stands for (it was an empty dictionary).
- `crypto.subtle.deriveBits` hashes passwords with Argon2 (id, i, d) and
  bcrypt and derives bytes with PBKDF2 and HKDF; `verify` with `"bcrypt"`
  checks a stored bcrypt string. Hashes share the server's hashing gate; a
  busy refusal a script lets escape answers 503 with `Retry-After: 1`.
- A JavaScript trigger or processor action saves with a global `Pagelove`
  object: `Pagelove.PUT`, `Pagelove.POST` (with a placement) and
  `Pagelove.DELETE`, each optionally on the element a selector matches. A
  refused save throws an error the action can catch.
- A save gives back what it saved: an instance (with its schema defaults)
  or a plain object of the item's properties. An instance a `PUT` gave back
  knows its address, so `Pagelove.PUT(instance)` saves it there again and
  `Pagelove.DELETE(instance)` deletes it.
- A method an action calls saves too, in either language; a method's save
  is refused in a `when` gate and while a page is built.
- Sessel has `Pagelove.POST(item, path, selector, placement)`.
- A JavaScript action can call a static Sessel method.

Reactions (docs snapshot 2026-11-23):

- A `when` written as plain text is a Sessel gate. A trigger with one used
  to be skipped, so its guard did not run.
- A page that reads the values out of a copy of `Context` is served
  `Cache-Control: private`.
- A `when` gate is read-only: a save inside it fails the request.
- Transition handler notifications are delivered at least once: a failed
  delivery is tried again with growing delay, up to 36 attempts, and is
  then parked for 30 days, holding up the later notifications for the same
  item and destination. Deliveries used to be a single attempt.
- A save whose notifications are too large (one over 256 KiB, a delivery
  header over 64 KiB, over 1 MiB or 1,000 in all) is refused with 422 and
  a `TransitionLimit` problem.
- A transition handler's `when` may be plain text or a JavaScript module. A
  condition that fails now refuses the save (500, naming no handler)
  instead of quietly skipping the notification.
- `Context.request.body` (and `ctx.request.body` in JavaScript) is parsed
  by content type, as in Liquid; `rawBody` is the text, null without a
  body.

Liquid (docs snapshot 2026-11-23):

- `request.body` is parsed by Content-Type: form fields (last value wins),
  parsed JSON, or the raw text; an empty body is `{}`.
- New `request.rawBody`, `request.host` and `request.queryString`;
  `request.authentication` and `request.authn` alias `request.auth`.
- `bcrypt` hashes input longer than 72 bytes by its first 72 bytes instead
  of failing.
- bcrypt and argon2 (Liquid and Sessel) check their estimated time against
  the budget before starting, and share the server's cores and Argon2
  memory fairly between sites: a site may use half the hashing slots and
  512 MiB; a refusal answers 503 with `Retry-After: 1`.

Sessel (docs snapshot 2026-11-23):

- `from` takes a computed source: a bracketed expression giving a path, a
  glob or a list of paths. `Class.search` takes a `from` option too.
- Reading a property with a dot types its text (integers, floats,
  booleans). `.microdata()` on a wrapper reads the first item inside it.
- `new Selector { … }` needs no `@schema` import.
- `try`/`catch` no longer catches running out of the request's budget.
- Methods are chosen by argument count; `Sessel.hasMethod` asks whether a
  call would find one.
- An item may have several types: it is found by each, and the first
  type's methods win.
- A search Map with a `null` value matches nothing.

MOVE:

- An element can be moved to another page of the site in one step. The
  source stream gets a DELETE and the destination stream a POST, with a
  shared `correlation`.
- An element MOVE answers with the moved element's ETag.

Authorization hardening PageLove documented after the port (docs snapshot
2026-11-23):

- A value substituted into a rule's selector is literal text and can no longer
  add selectors or break out of a quoted string.
- A Deny rule missing its actor, resource or method refuses broadly instead of
  being dropped.
- An element Deny narrows a page-wide Allow: selector writes to the protected
  element, an element around it or inside it are refused, and whole-page PUT,
  MOVE and POST must leave protected elements exactly as they were.
- A failed group lookup (`includes` erroring or over budget) refuses the
  request with 502 instead of treating the person as in no group.

Reading and writing:

- Request paths must be canonical (no `//`, `.` segments, backslashes or
  needless percent-escapes); others are 400 InvalidPath before any rule runs.
- A Range header naming more than one `selector=` is 400.
- POST placement is parsed strictly; anything but `; placement=<keyword>` is
  ignored and the body appended.
- A POST whose body is only whitespace is 422.
- A POST with no selector to a page that is not a template saves the body as
  the page instead of failing.
- A GET a trigger or processor ran on is `Cache-Control: private, no-store`
  unless a thrown HTTPResponse opts back in.
- Byte ranges: several ranges come back as `multipart/byteranges`, HEAD
  ignores `Range`, a weak `If-Range` never matches, unsatisfiable ranges get
  an error item, and pages and files advertise `Accept-Ranges: selector,
  bytes`.

QUERY (breaking):

- The public site runs no client-supplied query code. A `text/sessel`,
  `text/javascript`, `multipart/query`, other or untyped QUERY is 405 with
  `Accept-Query: text/css-selector`; a selector QUERY still works. Sessel
  QUERY moved to the authoring plane, which needs the authoring key.
- A wildcard method grant no longer lists PATCH in `Allow`.

## v0.3.0 — 2026-11-20

- Build with Go 1.27.4 and current dependencies. Go 1.26.0 left 38
  standard-library vulnerabilities reachable; govulncheck now finds none.
- Fix server JavaScript with modernc.org/quickjs v0.26 and later, which moved
  the VM's context pointer.
- Optional Sentry error reporting for `serve` and `host` via `SENTRY_DSN`
  (see docs/hosting.md). Managed hosting now logs its own storage and identity
  contract failures, which it previously answered with a bare 503.
- Managed hosting skips a site that was opened but never installed: temporary
  site pruning no longer fails on it every minute, and its reads answer 404,
  not 503. Pruning failures now name the site in the log.

## v0.2.1 — 2026-09-30

- Fix Linux worker memory accounting: a fresh JavaScript worker no longer
  inherits the host's old peak for its own memory limit. The worker's actual
  memory ceiling remains enforced. A subprocess regression test reproduces the
  failure before the fix.
- Includes the managed-identity changes below. The v0.2.0 tag's release job was
  blocked by this existing Linux issue; v0.2.1 is the published release.

## v0.2.0 — 2026-09-30

- Closing a site registry now prevents a late background scan from reopening
  its databases during shutdown or test cleanup.
- Managed hosting separates immutable authored versions from live participation,
  with site-scoped tickets, partitioned private sessions, current authorization,
  contribution management, ordered publication and bounded runtime resources.
- `pagelike.identity()` quietly restores an existing participant through an
  approved parent, including on another device. First-time visitors stay
  anonymous. Restoration adds no contribution and remains usable on identity
  outages; `participate()` remains the deliberate join path.
- Browser coverage includes real cross-device cookie/session behavior, forged
  parent replies, concurrent calls, logout and missing parent responses.
- Published documentation now includes managed-host identity and its parent
  protocol, plus native specification and harness coverage. This is a pagelike
  extension, not a new PageLove compatibility claim.

## v0.1.0 — 2026-09-29

First public release.

- **Runtime.** A single Go binary and one data directory. Each site is one
  SQLite database (WAL, `synchronous=FULL`) plus content-addressed blobs.
  Writes and their change events commit together.
- **PageLove-compatible protocol.**
  - Selector-addressed GET/HEAD/PUT/POST/DELETE/MOVE, placements, conditional
    requests with fragment ETags.
  - OPTIONS, `QUERY` in css and Sessel modes.
  - A WebDAV authoring plane.
  - Server-sent events with replay, reset and echo suppression.
- **Document model as PageLove has it.** Trees are built from tokens, and
  every HTML write is stored in one serialized form (LO-15).
- **Declarative features.**
  - Authorization rules, local accounts and OpenID Connect.
  - Schemas, validators, uniqueness, references, shape constraints,
    transitions.
  - Includes, bindings, method elements, pagination, transient elements.
  - Liquid (autoescaped), Sessel, and sandboxed server JavaScript
    (QuickJS worker processes).
  - Triggers, processors and outbound HTTP.
- **pagelike extensions** (`/-pagelike/`):
  - experience versions;
  - participation records and shareable participation views;
  - `fork` (remix);
  - `export`/`import`, `backup`;
  - `migrate` from a PageLove host;
  - `events prune`.
- **Compatibility evidence.**
  - A differential harness of 1,426 cases. Locally, 1,358 pass and 0 fail.
  - On live PageLove, 603 cases ran: 578 match, 25 differ on purpose, 0
    unexplained.
  - See docs/compat/report.md.
- **Known limits.**
  - Windows builds are experimental: server-JavaScript workers get the
    engine's limits and deadlines, but no OS-level memory caps.
  - Every request parses the whole document, and writes to a site are
    serialized.

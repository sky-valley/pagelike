# Managed hosting

Managed hosting keeps an immutable authored version separate from live documents
under `data/` and uploads under `uploads/`. A publication contains an increasing
generation, a version identifier and its complete files. Replaying an older
generation cannot change the current application. Reusing a version identifier
with different bytes is refused. Each authored data seed is applied once, even
if a participant subsequently deletes its document. All publication changes
commit together in SQLite. Historical authored reads use the selected version;
authorization and shared participation use current rules.

The hosting HTTP boundary accepts separate control and edge credentials. Only
the control credential can install or disable a site. The edge can reach only
the public application plane; it cannot reach WebDAV, instance administration,
development impersonation or local login. Neither credential becomes app data.

The identity authority redeems a single-use site-scoped pass into a minimal
subject and a server-only session reference. Cookies are secure, host-only,
HttpOnly and partitioned. Authenticated requests and open streams check the
session reference with the authority, which owns logout and revocation. An
acceptance is remembered for less than a minute, so a logout or a revocation
there ends participation here within 60 seconds
([0008](decisions/0008-an-accepted-session-is-trusted-for-a-minute.md)). Public
reads continue anonymously when the authority is unavailable; a write fails
once the participant's last acceptance is no longer remembered. No external
account claims are disclosed by this protocol.

Removal ends serving and participation while retaining stored documents.
Temporary sites have a deadline that also bounds open streams. Browser copies
already delivered are outside the server's removal guarantee.

These are native hosting extension contracts, not claims about another server's
behavior. The local harness and hosting HTTP tests are their evidence.

Run `pagelike host --data /durable/path --listen 127.0.0.1:8788` behind a TLS
edge. Set `PAGELIKE_DOMAIN`, `PAGELIKE_ADMIN_TOKEN`, `PAGELIKE_EDGE_TOKEN`,
`PAGELIKE_IDENTITY_URL`, `PAGELIKE_IDENTITY_TOKEN`, and space-separated
`PAGELIKE_FRAME_ORIGINS`. All three credentials must differ. The identity URL
requires HTTPS except on loopback; parent origins may use loopback HTTP for
development. Public post origins always use HTTPS. The trusted edge sends the
original public authority, including an explicit port, in `X-Pagelike-Host`.

### Error reporting

`pagelike serve` and `pagelike host` send their own faults to Sentry when
`SENTRY_DSN` is set (`SENTRY_ENVIRONMENT` optional): Error-level log records,
handler panics with their stack, and the command exiting with an error. A
site author's mistakes (composition, templates, schemas, server JavaScript and
its budgets) are error documents for the author, not faults, and visitors' and
the edge's refusals are never reported. In managed hosting that includes the
identity authority being down or refusing a ticket; an answer outside its
contract is reported. An event carries fixed words only: the log message, the
Go type of the error or panic, and the request method. Paths, hosts, site
names, error text, headers and bodies stay in the local log. One fault is sent
at most once a minute.

The parent bridge is served at `/-/client.js`. A post calls
`pagelike.identity()` on load to restore an existing participant, and
`pagelike.participate()` when someone chooses to contribute. Only the runtime
can read the resulting session cookie. `/-/manage` exposes the caller's own
contributions, removal and reports. Creators may moderate all contributions.
Reports go to the configured authority's `/report` endpoint. Authentication
and instance administration routes from standalone mode are unavailable.

## Restoring a returning participant

```html
<script src="/-/client.js"></script>
<script type="module">
  const person = await pagelike.identity();
  if (person) {
    const response = await fetch('/-/contributions', { cache: 'no-store' });
    if (response.ok) console.log('Your existing contributions:', await response.json());
  }
</script>
```

`identity()` returns the opaque site identity or `null`. It checks `/-/me`
first; without a valid session it asks the approved parent to restore an
existing identity. The parent must check its signed-in person has previously
joined this site before issuing a ticket. A first-time or signed-out visitor
stays anonymous. No sign-in UI or contribution write happens during restoration.
A session is authority to act under the site's rules, not evidence of a saved
contribution; the app must read its own data or `/-/contributions` to show that.

The SDK returns `null` on refusal, network failure or a parent that does not
answer within five seconds. The initial session check is also bounded to five
seconds. Browsing remains usable. Results are not cached across calls, so a
later lookup observes logout. Simultaneous lookups share a request; deliberate
participation waits for an in-progress restoration. Missing browser support for
partitioned cookies is not bypassed by exposing the session reference to script.

### Parent bridge protocol

The parent validates the frame's exact window, origin and the exact request
shape before acting:

| Request from frame | Parent behavior |
|---|---|
| `{type: 'pagelike:ready'}` | Optional readiness notification; does not request identity |
| `{type: 'pagelike:identity', id}` | Quietly restore an existing site identity; never enroll or prompt |
| `{type: 'pagelike:participate', id}` | Deliberate participation, including sign-in when needed |

`id` is a fresh UUID. Reply to the requesting frame's exact origin with
`{type: 'pagelike:participation', id, ticket}` or
`{type: 'pagelike:participation', id, error: 'anonymous'}` when restoration is
inapplicable (`'unavailable'` for a failed lookup). The SDK accepts only its
configured parent origin, parent window and matching request ID. It redeems
the ticket with `POST /-/session` and returns the participant string, never
the server-only session reference. Deliberate participation rejects missing
identity; restoration resolves to `null`. Parent navigation/unmount must cancel
pending work, while the initial iframe `load` event must not cancel a request
its startup script already sent.

See the [managed identity tutorial](../site/content/build/managed-identity.md),
the [native contract](spec/hosting.md), and `e2e/tests/hosting*.spec.mjs` for
executable parent, two-browser, revocation and message-boundary examples.

Each site allows 10,000 live documents and 256 MiB of live bytes, with 100,000
contribution records. Removals and size reductions work at capacity. HTML data
is inert: scripts, event handlers, runtime configuration and template execution
are refused, including writes produced by processors and schemas. HTML
contributions must wrap text in elements so each can be removed independently.
Other data is validated JSON or plain text, bounded at 512 KiB. JPEG, PNG and
GIF uploads are decoded and re-encoded without metadata, bounded at 10 MiB
and 16 million pixels; GIF uploads retain their first frame as a still image.

The process admits at most 32 ordinary requests, four writes and 1,000 streams
concurrently. Excess work receives 503 and `Retry-After`. Set
`PAGELIKE_MAX_STREAMS` to a whole number of at least one for another stream
limit; a value the host cannot read stops it before it serves anything.

Size the stream limit to the machine. An open stream holds a connection and
about 180 KB of memory while events flow. Measured on one processor, with
every subscriber of one document reading it again at each event: 1,000
subscribers, half of them signed in, took a write a second with half of the
deliveries within 150 ms and all within 700 ms, using under half of the
processor and 180 MB; 2,000 anonymous subscribers took the same with half
within 170 ms and all within a second, using over half of the processor and
330 MB; 2,000 of whom half were signed in took four fifths of the processor
and 340 MB, with half of the deliveries within 300 ms and the slowest taking
up to four seconds. Each signed-in subscriber's session
is looked at every second, which takes about a quarter of a processor for
every 1,000 of them with nothing being written. Whatever proxies the host
needs room for the same number of connections: one that runs out answers for
every site behind it.

Deploy with bounded disk and process resources. To make a complete backup, run
`pagelike backup --data /durable/path --out /new/snapshot` beside the running
runtime and copy the snapshot off-host. The backup only reads the data
directory, and each site is copied in one read transaction, so the runtime
keeps serving; stopping it for a backup would refuse every request and end
every stream until it is back. It may run as root or as the runtime's user
([0007](decisions/0007-a-backup-only-reads.md)). No other command that opens
a site belongs beside a runtime that is taking uploads. Restore using the same binary, reconcile the
authority's current installations and removals, then reopen the edge.

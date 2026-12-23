# Managed hosting bridge

These are native extensions, not PageLove compatibility claims. Evidence is
inferred from the managed hosting contract in `docs/hosting.md`; HTTP harness
cases and browser tests verify the contracts.

## R-HOST-1 — Restore identity without enrolling a visitor

`/-/client.js` exposes `pagelike.identity(): Promise<string | null>`. It checks
the existing runtime session, then asks the approved parent to restore an
existing site identity. The parent decides eligibility and supplies a one-use
site-scoped ticket or an anonymous response. This call never requests a sign-in
prompt or writes a contribution. Missing, refused or unavailable identity returns
null, including when the parent does not answer. `participate()` remains the
explicit participation flow. Neither result is cached beyond an in-flight call;
logout must take effect on the next lookup.

Messages bind the exact parent window, configured parent origin and fresh request
ID. The exchange uses the existing secure partitioned session cookie. Concurrent
lookups share one restoration; deliberate participation waits for restoration
before opening a separate request. See `docs/hosting.md` for the wire protocol.

## R-HOST-2 — An accepted session is trusted for at most a minute

A request or an open stream that carries a participant's session asks the
identity authority whether the session still stands. An acceptance is
remembered for that site and session reference, for between 45 and 60 seconds
from the moment the question was sent; until then the authority is not asked
again. The spread keeps sessions that began together from all being asked
again in the same second. A refusal or a failure is never remembered: the next
request or stream check asks again, and a refusal ends what an earlier
acceptance left.

So a sign-out or a revocation at the authority ends participation here within
60 seconds, and an open stream closes at its first check after that. A
participant the authority accepted within the last minute can go on writing
through an authority outage until that minute is over. What the runtime knows
by itself applies at once, as before: a removed or expired site, and a session
that ended or expired here.

Evidence: inferred from the managed hosting contract in `docs/hosting.md`.
Cases: `HOST.identity.remembered`, `HOST.identity.revoked` (slow).

## R-HOST-3 — The host refuses what it cannot carry

The process serves a bounded number of requests at once, by kind: 32
ordinary requests, four writes, and as many event streams as it is told
(`PAGELIKE_MAX_STREAMS`, 1,000 when unset). One more of a kind is refused at
once with 503 and `Retry-After: 1`. The kinds do not borrow from each other:
full streams refuse no read and no write. A stream holds its place until it
ends. A stream limit that is not a whole number of at least one stops the
host before it serves anything.

Evidence: inferred from the managed hosting contract in `docs/hosting.md`.
Case: `HOST.limits.streams`.

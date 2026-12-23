# 0008: A managed host trusts an accepted session for a minute

- **Status:** accepted
- **Date:** 2026-12-23
- **Requirement:** `docs/spec/hosting.md` R-HOST-2
- **Evidence:** `internal/hosting/sessions_test.go`, harness cases
  `HOST.identity.remembered` and `HOST.identity.revoked`

## Context

In managed hosting a participant's session is a reference the identity
authority issued, and the authority owns logout and revocation. The runtime
asked the authority whether the reference still stood on every request that
carried it, once a second for every open stream of a signed-in participant,
and again for every event delivered to such a stream.

Measured on one processor with a stand-in authority: 64 open streams, half of
them signed in, and five writes a second made 67 calls to the authority for
each write; 2,000 streams, half signed in, made about 1,800 for each write.
The authority was asked the same question about the same session several
times a second, and its answer changes only when someone signs out or an
account is removed. An authority that slowed down slowed every signed-in
request with it, and one that failed closed every signed-in stream within a
second.

## Decision

1. **An acceptance is remembered for between 45 and 60 seconds**, for one
   site and one session reference, counted from before the question was sent.
   Until it lapses the authority is not asked again. The spread keeps
   sessions that began together, as after a restart, from all being asked
   about again in the same second.
2. **Nothing else is remembered.** A refusal or a failure is asked about
   again at the next request or stream check, and a refusal drops whatever
   an earlier acceptance left.
3. **What the runtime knows by itself is not delayed.** A removed or expired
   site, and a session that ended or expired on the runtime, are still read
   from the site on every request and every stream check.

## Consequences

- A logout or a revocation at the authority ends participation within 60
  seconds, where it was at the next request. For that long a signed-out
  participant can still write as themselves, and an open stream still
  delivers what they could read. The minute is short beside the lifetime
  of the session it guards.
- A participant accepted within the last minute keeps writing through an
  authority outage until that minute is over. Before, every write failed
  from the outage's first moment.
- The authority is asked about each active session about once a minute,
  whatever the number of requests, streams and events.
- An authority that can tell the runtime about a revocation could let an
  acceptance be remembered until the session expires. Nothing here depends
  on that, and nothing here provides it.

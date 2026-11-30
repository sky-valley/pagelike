---
title: Server-side work (requests are data)
description: Call models, process media or send notifications from a worker that holds the secrets, with the request and its result kept in the page.
---

# Tutorial — Server-side work: requests are data

Some work can't run in a viewer's browser: calling a model with a secret
API key, resizing a video, moderation, sending email. Triggers can gate a
request and send a webhook, but they don't hold secrets or use a
response. The pattern that fits the document model is to make the
**request itself a piece of data**:

1. The app appends a request element to its state, for example an
   `<li class="ask">` in `data/asks.html`.
2. A Processor rings a **worker**: an ordinary HTTP service you run
   anywhere. The worker holds the secrets, does the work, and writes the
   result into the same element.
3. Every viewer sees the result arrive over the event stream.

No secret is in the page, nothing blocks on a slow call, results are
shareable like any other data, and retries and quotas live in one place.
It runs on pagelike today with no extension, and on PageLove too. The
whole flow is tested end to end in `test/patterns/requests_test.go`.

## 1. The request document

```html
<!-- data/asks.html -->
<!DOCTYPE html>
<html><body><ul id="asks"></ul></body></html>
```

A participant asks by appending:

```sh
curl -X POST http://demo.localhost:8787/data/asks.html \
  -H 'Range: selector=#asks' -H 'Content-Type: text/html' \
  --data '<li class="ask" id="ask-42">a haiku about rain</li>'
```

Give each request an `id` (the app can make one with
`crypto.randomUUID()`), so the worker can answer exactly that element.

## 2. Who may write what

Anyone may ask; only the worker may answer. The worker signs in as an
account of the site with its own role, so the rules say exactly what it
may change. Authoring keys are never used for this: they are not an
end-user identity, and authoring-plane writes don't notify viewers.

```html
<!-- _rules.html -->
<table>
  <tr itemscope itemtype="https://pagelove.org/AuthorizationRule">
    <td itemprop="actor">*</td><td itemprop="resource">/data/asks.html</td>
    <td itemprop="method">GET</td><td itemprop="selector"></td><td itemprop="action">Allow</td></tr>
  <tr itemscope itemtype="https://pagelove.org/AuthorizationRule">
    <td itemprop="actor">*</td><td itemprop="resource">/data/asks.html</td>
    <td itemprop="method">POST</td><td itemprop="selector">#asks</td><td itemprop="action">Allow</td></tr>
  <tr itemscope itemtype="https://pagelove.org/AuthorizationRule">
    <td itemprop="actor">role:worker</td><td itemprop="resource">/data/asks.html</td>
    <td itemprop="method">PUT</td><td itemprop="selector">#asks &gt; li</td><td itemprop="action">Allow</td></tr>
</table>
```

```sh
pagelike user add --site demo worker --roles worker --password-stdin
```

Add a schema or a Trigger if participants' asks need limits (length,
how many per person); the worker's answers go through the same checks.

## 3. Ring the worker

A Processor runs after the write is stored and sends a webhook. The
webhook is only a doorbell: it carries no secret and no data the worker
must trust, because the worker reads the requests from the document.

```html
<!-- _processors.html -->
<div itemscope itemtype="https://pagelove.org/Processor">
  <meta itemprop="resource" content="/data/asks.html">
  <meta itemprop="method" content="POST">
  <div itemprop="action" itemscope itemtype="https://pagelove.org/HttpRequest">
    <meta itemprop="url" content="https://worker.example/ring">
    <meta itemprop="body" content="new ask">
    <meta itemprop="retry" content="3">
  </div>
</div>
```

On pagelike, outbound requests to private or loopback addresses are
refused unless the operator allows them (`serve --outbound-allow`).

## 4. The worker

The worker answers the doorbell at once (202), then signs in as `worker`
(`POST /auth/login` with its username and password; keep the session
cookie and sign in again on a 401), reads `data/asks.html`, and answers
every open request:

```
GET  /data/asks.html                         → find li.ask:not(.done)
PUT  /data/asks.html  Range: selector=#ask-42
     <li class="ask done" id="ask-42">a haiku about rain<output>…</output></li>
```

The document is the queue, so the worker is idempotent by construction:
a second pass, a retried webhook or a restart finds nothing open. Poll
now and then as well, so a missed doorbell only delays an answer. Mark
an element `class="ask working"` first if the work is slow and you run
more than one worker.

Viewers subscribed to the page (`Accept: text/event-stream`) receive the
answer as a `PUT` mutation of `#ask-42`.

## What goes where

| Concern | Where it lives |
|---|---|
| Secrets (model keys, SMTP) | the worker only |
| Who may ask, and how much | rules, schemas and Triggers on the request document |
| Who may answer | the worker's role in the rules |
| Retries | the Processor's `retry`, plus the worker's own polling |
| Quotas and cost | the worker, which sees every request in one place |
| Results | the page: shareable, cached, streamed like any data |

pagelike ships no worker SDK: a worker needs only HTTP, an HTML parser
and a CSS selector engine, which every language has.

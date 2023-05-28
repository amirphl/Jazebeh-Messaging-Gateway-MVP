# Fresh batch message status design

## Intent and scope

Customers need a batch status lookup that reports Candoo's current result rather than the gateway's asynchronously refreshed database snapshot. Make the existing `POST /v1/messages/lookup` perform fresh provider lookups. Keep the current request and response shapes and tenant scoping.

Keep POST: this existing route carries message IDs and/or client message IDs in a JSON body. GET request bodies are not reliably supported, while encoding a batch in the URL risks length limits and exposes IDs in URL logs. Limit each request to at most 100 total identifiers across both arrays.

## Goals and non-goals

- Return only statuses obtained from successful Candoo lookups for the requested, tenant-owned messages.
- Never substitute the stored status when a message has not been submitted, Candoo is unavailable, or Candoo omits or returns an unrecognized status.
- Preserve the existing single-message GET and report behavior; those continue to expose stored gateway state.
- Do not add a new route, schema, persistence side effect, or provider retry.

## Approaches

- Make the existing batch lookup fresh (selected): preserves the existing batch API and gives its callers the requested behavior; provider latency and availability now affect this endpoint.
- Add a separate fresh-status endpoint: preserves current lookup semantics but adds a route and risks customers continuing to use the stale lookup.

## Behavior and constraints

Resolve requested IDs within the authenticated customer's account. Require every matched message to have been submitted before querying Candoo. Query through the existing provider adapter, respecting its active/archive selection, configured status batch limits, and shared status rate limiter. Map only recognized Candoo observations into the existing message details. Treat incomplete provider results as an error for the whole request; never return a partial response filled with stored values. Existing omission of IDs that do not match tenant-owned messages is retained to avoid exposing cross-tenant existence.

Document that batch lookup is live and can fail when fresh provider data is unavailable. The endpoint remains bounded by the existing request size and request timeout; status checks must respect `CANDOO_STATUS_ENABLED` and its configured provider rate.

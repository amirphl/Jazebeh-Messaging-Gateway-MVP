# Production deployment handoff — December 2026

This records observations supplied during the December 16 deployment session. It is not a live inventory: verify the current containers, image, configuration, network addresses, and service health before taking action. Do not put credentials, phone numbers, customer keys, or message contents in this document.

## December 30 update for the next rollout

Review the [open high-priority defects](KNOWN-ISSUES.md#high-priority) and [outstanding release checks](KNOWN-ISSUES.md#remaining-release-checks) for the current working tree. H4 concerns wallet refunds, H5 concerns queued SMS validity and H6 concerns admin screen locking. The earlier deployment observations below do not verify these changes.

For the next rollout, include gateway migrations through 009 and, if the console is installed, administration upgrades through 003. Preserve the existing secrets. Follow the [console upgrade procedure](administration.md#upgrading-an-existing-console) and verify [worker readiness and admission](prepaid-operations.md#processing-readiness) separately from provider delivery.

The [1.1 verification record](VERIFICATION.md) covers a separate local environment. This session did not deploy 1.1 to production. Follow the [prepaid upgrade runbook](prepaid-operations.md) before upgrading. Migration 005 requires explicit exclusive assignments even for the environment key. Migration 006 binds the database to the existing provider master key, isolates cooldowns and restores recorded conflicts to manual review. Check sender ownership, pricing and funding before opening admission.

## Deployment and recovery

- The Ubuntu checkout was `/srv/Jazebeh-Messaging-Gateway-MVP`, Compose project `jazebeh-messaging-gateway-mvp`. The host also runs the Yamata stack and other containers. The gateway app was bound to host `127.0.0.1:8080`; PostgreSQL had no published host port.
- The server checkout at `4ec62e2` had a local Compose modification: it used the locally imported `jazebeh-gateway-mvp:local` app image instead of building, and an unpinned `postgres:18.7-alpine3.25` tag. The app image's source commit was not independently verified. Do not assume a script's `build` step rebuilds this image when Compose has no build configuration.
- Initial database setup failed because the PostgreSQL container could not read the bind-mounted `deploy/01-app-role.sql`. The initialized volume persisted, so the entrypoint skipped initialization on restart. The operator ran that file through `psql` standard input using the gateway database administrator. The `jazebeh_app` role then authenticated and had `CREATE` on `public`. Do not rerun this non-idempotent role creation blindly or delete the volume; diagnose existing state first.
- The subsequent deployment reported success, the gateway app and database were healthy, and `/health` returned `admission_open=true`, `sending_enabled=true`, `status=ok`. Inbound was disabled. The script reported a pre-migration backup under the checkout's `backups/` directory. A successful health check and provider-balance command do not prove handset delivery or capacity. Verify off-host backups and restore on a separate database.
- The other containers in the supplied `docker ps` output remained running with prior uptimes; this does not establish their application health or exclude resource contention. The Yamata Nginx Sentry forwarder was already unhealthy in both snapshots. The gateway's configured memory limits were 8 GiB for PostgreSQL and 2 GiB for the app; monitor shared memory, disk, WAL, CPU and I/O.

## Nginx and client IP trust

- The operator connected `yamata-nginx-beta` to `jazebeh-messaging-gateway-mvp_egress` and added an `api.jazebeh.ir` virtual host targeting `jazebeh-messaging-gateway-mvp-app-1:8080`. At that moment, Nginx was `172.19.0.3` and the app was `172.19.0.2` on that network. These are historical dynamic addresses, not durable identities.
- `TRUSTED_PROXY_CIDRS=172.19.0.3/32` was proposed, not confirmed applied or verified. Before trusting a peer, verify its current source address and that Nginx overwrites `X-Real-IP` with the correct client address; inspect `/etc/nginx/proxy.conf` and any upstream real-IP configuration. Do not trust a broad network without understanding who can connect. If the trusted IP can be reassigned, another container could inherit that trust. With the setting empty, the gateway rate-limits by socket peer, so proxied clients may share an IP bucket.
- Confirm the effective request-body limit supports the gateway's 8 MiB limit, validate the entire Nginx configuration before reload, and test the HTTPS route and forwarded client IP. The proxy include, Nginx reload, public route, and final trust configuration were not evidenced in this session. The existing Nginx serves other applications; assess reload effects on them.

## Customers and canary

- A test customer and API key were created, and a sender was created and assigned for outbound use. The operator must independently verify that the configured source number is approved by Candoo. No real-customer account creation was evidenced. Outbound sender sharing requires authorization; inbound ownership is separate and limited to one customer per sender.
- The read-only production canary passed. The attempted live canary stopped at sender validation because the customer UUID was entered instead of the `snd_...` sender ID. It stopped before send confirmation and submitted no SMS in that attempt. A later successful two-phone canary was not evidenced.
- After deployment, follow the [two-phone production canary](../README.md#production-canary) with `--end-to-end` to verify outbound delivery, fresh status, reports and a unique inbound reply from each phone.
- The outbound-only `scripts/production-canary.py --send` makes two billable test submissions after confirmation, checks idempotent replays and polls status. Its private record contains request data and idempotency keys but not the API key. Preserve it for reconciliation when a request outcome is uncertain; a fresh run uses new IDs and can send more messages. Confirm receipt on both phones. High-load capacity needs separate measured testing against an isolated database and mock provider, plus production monitoring; the canary cannot establish it.

## Message and provider behavior

- Customers supply a per-customer unique `client_message_id` and an idempotency key; the gateway generates a globally unique database message UUID. Matching retries using the same idempotency key return the original result. Reusing the client ID with a new key conflicts; reusing an idempotency key for a different request conflicts. Customer queries are tenant-scoped.
- Message detail and reports return stored state. In 1.1, `POST /v1/messages/lookup` obtains fresh observations without settlement. Verified final states stop automatic polling; an operator may schedule `status-recheck` without resending. Records are retained by the current MVP, subject to storage, backup, and availability limits.
- Provider response shapes, contracted rates, timezone, archive lookup semantics, and inbound behavior require provider/sandbox confirmation. Never infer a safe live rate from server core count. Changing `CANDOO_CORRELATION_START` after the initial migration does not reseed the existing sequence; coordinate ranges when sharing the provider account.

# Personal data inventory and retention

What personal data the Omega skeleton stores, where, for how long, and what
removes it. An application built on Omega adds its own tables: extend this
inventory with them before going to production.

## Inventory

| Where | Personal data | Purpose | Retention today | Removed by |
|---|---|---|---|---|
| `users` | name, email, bcrypt password hash, role, preferred currency, email verification time, timestamps | the account | while the account exists, then `auth.anonymize_after_days` (`AUTH_ANONYMIZE_AFTER_DAYS`, 30 by default) after a deletion: users are soft-deleted (`deleted_at`) and the row is kept, then anonymised | the daily `anonymize-deleted-users` task (`app/services/privacy`): name becomes `Deleted user`, email `anonymized-<id>@anonymized.invalid`, password hash emptied, token version bumped, the account's `refresh_tokens` deleted. Only the id, role, currency and timestamps remain. `0` turns the task off |
| `refresh_tokens` | token id (not the token), user id (`subject`), login family, used/expiry times | session rotation and replay detection | until expiry (`AUTH_REFRESH_TTL`), spent tokens included | hourly `purge-expired-tokens` task (`purge_tokens` job, `app/jobs/purge_tokens.go`) |
| `login_attempts` | normalised identifier (usually an email) and client IP address | per-account sign-in throttling | the throttling window (`app.ratelimit.account.window`, 15 min by default), at most about an hour | hourly `purge-login-attempts` task |
| `jobs.payload`, `jobs.last_error` | whatever a job carries; the skeleton's `welcome_email` holds an email and a name | background work | deleted on success; **failed jobs kept 7 days** | `Complete` deletes the row; the six-hourly `sweep-old-jobs` task removes failed jobs older than 7 days. Payloads are never copied into `last_error` (`internal/queue/queue.go`, `failure`) |
| `billing_customers`, `billing_subscriptions` | user id, Stripe customer and subscription ids, plan, status | billing (only with `BILLING_ENABLED=true`) | as long as the account | nothing automatic |
| `audit_logs` | actor id (`user_id`), action, subject (table and id), the columns that changed on `users` with their old and new values (name, email, role, ...; secret columns stored only as `{"redacted": true}`), client IP address of the actor or of the sign-in | the audit trail: who changed an account, sign-in successes, failures (matched account id only, never the typed email or password) and throttling, and session events: sign out of one login (`auth.logout`), sign out everywhere (`auth.logout_all`), password change (`auth.password_changed`), a replayed refresh token whose login was revoked (`auth.refresh_reused`, no actor) and the sessions cut when a provider reclaims an unverified account (`auth.sessions_revoked`). Session events store the account id, the action and the client IP only, never a token, token id or login family (`internal/audit`) | `audit.retention_days` (`AUDIT_RETENTION_DAYS`, 365 by default) | the daily `prune-audit-logs` task. When an account is anonymised, its entries lose their recorded values and IP addresses, and one `users.anonymized` entry is written. No HTTP route publishes the table |
| `billing_events` | Stripe event ids and types only | webhook idempotency | indefinitely | nothing automatic (no personal data) |
| Request logs (stdout) | client IP, method, path with its query string (credential-like parameter values replaced by `REDACTED`, `internal/kernel/redact.go`), status, request id, signed-in user id | operations, security | whatever the log pipeline keeps | the log pipeline: set a retention (30 to 90 days is common) |
| Application logs | user ids and emails may appear in messages written by the application | operations | same | same |
| Backups | everything above | recovery | 7 daily, 4 weekly, 12 monthly (`docs/operations/backup-restore.md`) | rotation of the backup store |
| SQLite file (single node) | everything above | — | — | file permissions: the file is created with the process umask; restrict it to the service user (`chmod 600`, `umask 077`) |

Not stored by the skeleton: payment card data (Stripe Checkout keeps it),
plain passwords, access tokens, refresh tokens themselves.

## Consent

The skeleton collects only what an account and its security need (contract and
legitimate interest bases). It records no consent and sets no tracking cookie;
the auth cookies (`AUTH_COOKIES=true`) are strictly necessary. An application
that adds marketing email, analytics or optional profiling must record the
consent itself (what, when, which text version) and honour its withdrawal.

## Rights of the people concerned

There is no built-in export or erasure endpoint. Until an application adds
them, an operator handles requests by hand:

- **access / portability**: export the user's `users` row and the rows of the
  application's own tables that reference the user id;
- **erasure**: a soft delete is **not** an erasure on its own. The daily
  `anonymize-deleted-users` task anonymises an account
  `auth.anonymize_after_days` after its deletion (see the inventory). To erase
  sooner, soft-delete the account and run the task with a shorter delay, or
  hard-delete the row (`DELETE FROM users WHERE id = ?`, after the application's
  own tables and the user's `billing_*` rows, which reference it with
  `RESTRICT`).
- **Stripe is manual**: neither path touches Stripe. The `billing_customers` and
  `billing_subscriptions` rows keep the Stripe customer and subscription ids
  after an anonymisation (they reference only the user id). For an erasure
  request, cancel the subscription and delete the customer in the Stripe
  dashboard or API (`DELETE /v1/customers/{id}`), then delete the user's
  `billing_*` rows. Stripe keeps what its own legal obligations require.
- Backups age out with their retention: document that delay in the privacy
  notice rather than editing backups.

## Breach procedure

A suspected leak of any of the data above is a P1 incident
(`docs/operations/incident.md`). In addition: preserve logs and evidence,
rotate `AUTH_SECRET` and the affected credentials, list what data and which
people are concerned, and inform the data protection officer at once:
under the GDPR the supervisory authority must be notified within 72 hours of
becoming aware of a breach that risks people's rights, and the people
themselves when the risk is high.

## Gaps (open)

- Anonymisation does not reach Stripe or the application's own tables: extend
  `app/services/privacy` with every table an application adds that holds
  personal data, and delete the Stripe customer by hand (see above).
- Application logs written before an anonymisation may still name the person
  until the log pipeline's retention removes them.
- Request logs redact the values of credential-like query parameters (token,
  code, state, password, secret, key, signature and their prefixed, suffixed
  and camelCase forms, OAuth/PKCE/SAML parameters, addresses nested in a
  redirect). The redaction goes by name: a credential sent under an unusual
  parameter name, or inside the path itself (`/verify/<token>`), is logged as
  it is. Do not put secrets in paths.
- The audit trail covers changes to `users` (role, email, password as a
  redacted change, token version bumps), sign-ins and the session events
  listed above. It has no read route or export: operators query `audit_logs`
  directly.

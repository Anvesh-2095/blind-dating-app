# Auth Service — Overview

**Status:** Design decided, not yet built. Every other service already assumes this shape.
**Owner:** whoever picks this up next — this doc is the brief for that handoff.
**Full detail:** `docs/03_SYSTEM_ARCHITECTURE.md` §5.1, and `CLAUDE_CODE_CONTEXT.md` §8.5a.

---

## What it is

One service, one job: **issue JWTs at login.** It is never called to validate one — every other
service (Pooling, Matching Engine, Chat Engine, embedding_service, User & Profile Core, the
Gateway) verifies tokens itself, locally, using a public key it already holds.

This is the standard "one issuer, many local verifiers" pattern, chosen specifically so that
identity checks never cost a network hop and the Auth Service going down doesn't take every
other service down with it.

## Core mechanism: RS256, asymmetric

- **Auth Service holds the private key**, signs a token at login.
- **Every consuming service holds only the public key**, verifies in-process.
- A leaked public key is harmless — it can verify, not mint. A leaked private key is the only
  real compromise, and only the Auth Service ever has it.

**Why not HS256 (shared secret)?** With a shared HMAC secret, any service that can *verify* a
token can also *mint* one, so a single leak anywhere is a full identity compromise across the
whole system. RS256 avoids that by construction.

**Why not OAuth2 token introspection** (resource server calls the auth server per request to
validate)? Rejected — that's a network round trip on every request (1–20ms) and means an Auth
Service outage takes every dependent service down with it. RS256 local verification has neither
problem.

**Measured cost** (Go `crypto/rsa`, this machine):

| Operation | Cost |
|---|---|
| RS256-2048 verify | ~37 µs |
| RS256-2048 sign | ~1,150 µs |
| RS256-4096 verify | ~343 µs |

Use 2048-bit keys — 4096 is ~9x slower to verify for no real threat-model benefit here. For
scale: a local Redis round trip is ~200µs–1ms, so a JWT verify costs roughly 5–20% of one Redis
call. It will not show up in any latency budget, even where a request gets verified twice
(e.g. Gateway and Pooling both verify independently — still under 80µs combined).

## Key distribution: JWKS, not a static file

Don't ship the public key as a file every service reads at boot (`JWT_PUBLIC_KEY_PATH` — this is
what matchmaking does *today*, as a placeholder). That works until the signing key needs to
rotate, at which point every consuming service needs a redeploy just to pick up the new key.

Instead, the Auth Service exposes a **JWKS endpoint** (`/.well-known/jwks.json`, the standard
shape). Consumers fetch it at boot and refresh on an interval (e.g. every 10–15 min). Rotation
then just means publishing a new key at that endpoint — no redeploys anywhere else. Because the
fetch is per-interval, not per-request, this still adds nothing to the request path.

## Token verification rules (every consumer enforces these identically)

1. **RS256 only.** Reject any token whose header declares a different algorithm — explicitly
   including `none` and `HS256`. Accepting multiple algorithms is the classic
   "algorithm-confusion" attack: a verifier that accepts both RS256 and HS256 can be tricked into
   treating the *public* RS256 key as an HMAC *secret*, letting an attacker self-sign tokens.
2. Verify signature → check `exp` hasn't passed → require non-empty `sub`.
3. **`sub` is the only legitimate source of user identity.** Never read a user ID from the
   request body — any authenticated caller could otherwise act as anyone by editing one field.
   This exact rule is matchmaking's Invariant 2 and applies system-wide.
4. On any failure: `401`, no detail in the response body about *why* (don't help an attacker
   iterate).

A working reference implementation of **all four rules** exists at
`matchmaking/internal/auth/jwt.go` (complete as of 2026-09-22: `LoadPublicKey`, `Middleware`,
`UserID`, 24 tests). Read it before reimplementing this in another service, even in another
language.

Two details in it that are easy to get wrong and are worth copying deliberately:

- **RS256 is pinned twice** — `jwt.WithValidMethods([]string{"RS256"})` *and* a
  `token.Method.(*jwt.SigningMethodRSA)` check inside the keyfunc. Redundant on purpose: this is
  the one place where a single missing check is a total compromise. Verified empirically — a
  verifier that trusts the token's own `alg` header accepts a forged token and hands the attacker
  whatever `sub` they named; either defence alone rejects it.
- **Expiry must be *required*, not merely validated.** golang-jwt (and most libraries) check `exp`
  only if the claim is present, so a token carrying no `exp` at all verifies forever. Use
  `jwt.WithExpirationRequired()` or your language's equivalent.

**No HMAC algorithms, anywhere, ever.** This isn't "prefer RS256" — HS256 (or any symmetric
algorithm) must never be an *accepted* value for `alg`, full stop. The reason is the exact attack
above: the RS256 public key is published (JWKS is meant to be public), so any verifier that will
also accept HS256 can be handed a token forged with that public key used as the HMAC secret, and
it will validate. There's no partial version of this fix — accepting RS256 *and* HS256 is exactly
as broken as accepting HS256 alone, because the attacker just picks HS256. `matchmaking`'s
`jwt.go` already reflects this: `signingMethod` is a single pinned constant, not a configurable
list, and HS256 appears in the codebase only inside `jwt_test.go` as a case that must be rejected.

**External reference:** [jwtauditor.com — JWT Algorithms](https://jwtauditor.com/docs/reference/jwt-algorithms.html)
confirms the same direction from the outside — RS256 (or ES256/PS256/EdDSA) recommended for
multi-server setups, HS256 flagged as workable only with a strong secret on a single-server setup,
`alg: none` called out as something a library must be made to reject explicitly, and a 2048-bit
RSA minimum (matches `minKeyBits` in `jwt.go`). **Gap worth knowing:** that page does not mention
the RS256/HS256 algorithm-confusion attack at all — "prefer RS256" on its own doesn't tell an
implementer that *accepting* HS256 alongside it is the actual vulnerability. The double-pinned
check in `jwt.go` is what closes that specific gap, and is the part worth copying, not just the
general algorithm preference.

## Revocation: Redis blocklist (decided)

A JWT can't be un-issued — it's valid until `exp` no matter what happens afterward. That's a
real problem for bans: `user-flagged → ban` (moderation's real flow) needs a banned user's
access cut off *now*, not whenever their token happens to expire.

**Decision: a Redis blocklist, not short-lived tokens.** It's exact (the ban bites on the very
next request, not after some window), and it's cheap specifically in this system because the
Gateway already does a per-request Redis read for `cooldown:{user_id}` — the revocation check
rides along in that same lookup at near-zero marginal cost. `user-flagged` is what writes the
block entry. The Chat Engine's existing forced-WebSocket-close handles the *live* session; the
blocklist is what stops the *next* request or reconnect.

## Where this plugs into the rest of the system

This is not a matchmaking-specific decision — it's the identity primitive every service uses:

| Service | How it uses this |
|---|---|
| **API Gateway** | Verifies the token first (entry point), checks `cooldown:{user_id}` + the revocation blocklist in the same Redis read, attaches vectors, forwards to Pooling |
| **Spatial Pooling (matchmaking)** | Verifies independently — does not trust the Gateway for identity, only for the vectors it attached. `sub` → `user_id`, never the body |
| **Matching Engine** | Never sees a token — receives an already-verified `user_id` inside the queue payload |
| **Real-Time Chat Engine** | Verifies at WebSocket handshake the same way — `sub` is the identity for the connection |
| **embedding_service** (AI Profile Builder) | Onboarding is per-user and writes back to that user's profile — needs the same local verification to know whose session this is, not just trust the Gateway |
| **User & Profile Core** | Consumes `user-flagged` to write the ban + blocklist entry; owns revocation enforcement alongside the Gateway |

**The practical implication for embedding_service and chat_service specifically:** implement the
same verification rules (RS256-only, `sub`-is-identity, JWKS-based key fetch) independently in
each, rather than trusting an upstream service's say-so about who the caller is. That's not
extra defensiveness for its own sake — it's the same reasoning matchmaking already applies to
the Gateway: a service that can be reached directly (bypassing the Gateway) must not silently
trust whatever identity a request claims.

## Build order

**Built after matchmaking is complete.** Not currently blocking. When picked up:

1. Token issuance (login, `sub` + `exp` claims, RS256 signing with a securely-stored private key).
2. JWKS endpoint.
3. Redis blocklist write path, consumed by the Gateway's existing cooldown-check lookup.
4. Migration note for matchmaking: `auth.LoadPublicKey(path)` needs a JWKS-fetching sibling (or
   a small `KeyProvider` interface with file and JWKS implementations) plus a cached refresh —
   already anticipated, not a surprise when it lands.

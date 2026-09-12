# Profile Creation, Verification, Moderation & Session Penalties

**Scope:** Everything about how a user's profile comes into existence (manual and LLM-assisted), how catfishing is checked for, how harassment is moderated, and the full rejection/ghosting penalty system.
**Status:** Mixed — profile creation V1 and the session/penalty rules are frozen and binding (`01a_Matchmaking_Design_Frozen_v1.md`). The LLM onboarding flow, ML catfish verification, and the NLP moderation service are all **deferred to V2** per the frozen design's explicit deferral list — flagged clearly throughout, including one naming discrepancy worth resolving (see §4's note).
**Companion documents:** `00_Dating_App_Algorithm_Selection_Guide.md`, `01a_Matchmaking_Design_Frozen_v1.md`, `01b_Technical_Specification_Real-Time_Blind_Matchmaking_Platform.md`, `02_MATCHMAKING_ALGORITHM_DESIGN.md`, `03_SYSTEM_ARCHITECTURE.md`.

---

## 1. Profile Creation (V1)

### 1.1 Manual form fields

The V1 flow is: the mobile client POSTs form data to the **User & Profile Core** (Spring Boot), which vectorizes the static traits and writes to PostgreSQL. The category structure was defined across the conversation as four trait domains, each with its own extraction rules rather than one generic "preferences" blob:

- **Music** — genre, BPM (tempo), language. The intent (from the original planning discussion) was to eventually pull this from a connected Spotify/Apple Music API rather than free-text entry, converting a user's listening history into genre distributions, an average BPM, and language flags.
- **Books** — genre, author, era.
- **Cinema** — genre, language.
- **Travel** — categorical tags such as beaches, mountains, cities, adventure.
- **Subjective/open-ended questions** — e.g. "perfect date idea," "way of expressing love." These are free-text, and unlike the four structured categories above, they're the ones intended to be converted into embeddings (see §1.3) rather than parsed into discrete features.

**A gap worth naming:** the thread never specified the *exact* field list, input widget types, or validation rules for the manual form (e.g., is genre a single-select or multi-select; is BPM auto-derived or user-entered) — that level of detail hasn't been decided yet and would need to be worked out before building the actual form UI or the Spring Boot DTOs for it.

### 1.2 JSONB structure for `profile_attributes`

The `profile_attributes` column on the `users` table (see `03_SYSTEM_ARCHITECTURE.md` §2.1) is deliberately schemaless — it exists specifically so that new profile fields can be added later without a database migration. Based on the categories in §1.1, a representative shape would look like this:

```json
{
  "music": {
    "genres": ["indie", "lofi"],
    "avg_bpm": 96,
    "languages": ["en", "hi"]
  },
  "books": {
    "genres": ["sci-fi", "literary-fiction"],
    "authors": ["Ted Chiang"],
    "era_preference": "contemporary"
  },
  "cinema": {
    "genres": ["drama", "thriller"],
    "languages": ["en"]
  },
  "travel": ["mountains", "cities"],
  "subjective": {
    "perfect_date": "A quiet evening walk followed by street food.",
    "expressing_love": "Small consistent gestures over grand ones."
  },
  "freeform_tags": ["night-owl", "dog-person"]
}
```

**This structure is illustrative, not specified** — the thread established *that* these categories exist and roughly what each one holds, but never froze an exact JSON schema for `profile_attributes`. Treat the shape above as a reasonable starting proposal, not a locked contract.

### 1.3 Vector generation from profile data

Two distinct extraction paths exist, matching the split in §1.1:

- **Structured categories (music, books, cinema, travel)** get converted into fixed-dimension numeric vectors by rule-based feature extraction — e.g., a genre gets mapped to a position in a fixed genre-embedding space, BPM is normalized into a numeric feature, and so on. These become `music_vector`, `books_vector`, `cinema_vector`, and `travel_vector` in the `user_vectors` table.
- **Subjective/open-ended answers** are the input to an embedding model (see §2.3) rather than a rule-based extractor — this is explicitly called out as the reason the LLM/embedding pipeline exists at all, since free text doesn't have a fixed feature space the way "genre" does.

The **chat-style vectors** (`own_chat_style_vector`, `preferred_chat_style_vector`) are notably *not* populated at profile-creation time at all — they start empty/neutral and are populated later, asynchronously, from real chat telemetry (message length, sentiment, reply cadence, emoji density) once the user actually starts chatting. This is why the matching algorithm's dynamic weight normalization (`02_MATCHMAKING_ALGORITHM_DESIGN.md` §2.2) matters so much for new users — a user with zero chat history has `I_chat_style = 0` for every comparison until they've actually had at least one conversation.

---

## 2. Profile Creation (V2, Deferred)

**Status: explicitly deferred.** Per the frozen design's deferral list (§13), the "LLM profile builder (FastAPI)" is not in scope for V1. It's included here because the architecture and flow were fully designed, even though it isn't being built yet — advertised as a **premium feature**, not a required onboarding path (users can always create a profile manually, per §1).

### 2.1 LLM onboarding flow

The user converses with an AI onboarding agent instead of filling out a form:

1. The client opens a session with the **AI Profile Builder** (FastAPI).
2. The agent asks open-ended prompts conversationally — e.g., "What does your perfect Sunday look like?" — rather than presenting a static form.
3. The user's replies are sent to an LLM (OpenAI/Gemini-class model) with a system prompt instructing it to extract structured attributes (hobbies, music taste, dating preferences) as JSON.
4. The structured JSON is validated (§2.2) and, separately, the raw subjective text is passed through an embedding model (§2.3).
5. The finished payload is forwarded to the **User & Profile Core** for persistence — the AI Profile Builder never writes to PostgreSQL directly (per `03_SYSTEM_ARCHITECTURE.md` §5's dependency table).

### 2.2 Pydantic schema extraction

This is the specific reason FastAPI/Python was chosen over Spring Boot for this service (`03_SYSTEM_ARCHITECTURE.md` §3). Libraries like `instructor`, layered on top of Pydantic, let you declare the exact JSON shape you expect back from the LLM as a typed schema, and get automatic retries if the LLM's output fails validation against it — dramatically less boilerplate than the equivalent enforcement in Java, and part of why Python remains the default choice for LLM orchestration work generally (alongside framework-level tooling like LangChain, LlamaIndex, and LiteLLM being Python-first).

### 2.3 Text embedding generation

The subjective, free-text answers (see §1.3) — "perfect Sunday," "way of expressing love," etc. — are run through a dedicated text embedding model (`text-embedding-3-small` was the specific model named during planning) to produce the `subjective_vector`. This is stored via `pgvector`, alongside the structured trait vectors, and participates in the matching formula the same way the structured vectors do — it's just one more category in the dynamic-weight-normalized score.

**Event flow note — a discrepancy worth flagging:** the original technical specification describes the AI Profile Builder publishing a `ProfileVectorizedEvent` to Kafka, consumed by Spring Boot to persist the result. Later in the same conversation, this was simplified to direct internal REST/gRPC from FastAPI to Spring Boot instead — "forwards the cleaned payload to the User & Profile Service via internal REST or gRPC" — and that simplified version is what's reflected in `03_SYSTEM_ARCHITECTURE.md`'s dependency table. Since this entire feature is deferred to V2 anyway, this isn't an urgent inconsistency to resolve, but whichever version gets built first should be the one actually implemented, not both.

---

## 3. Catfish Verification

### 3.1 V1 stub behavior

When a user registers, they hit a `/verify` endpoint on the User & Profile Core. In V1, this stub does nothing meaningful — it unconditionally returns `{"verified": true}` and sets `is_verified = true` on the `users` row. This exists purely so the rest of the system (the `is_verified` column, the banning flow in §4.3 which flips it to `false`) has something to build against, without blocking V1 launch on an actual anti-catfishing model.

### 3.2 V2 ML approach (deferred)

The planned V2 replacement: the `/verify` endpoint routes an uploaded selfie to a dedicated Python ML service for biometric gender/catfish validation — i.e., checking that the person in the photo plausibly matches the stated gender, and implicitly, that a real photo was submitted at all rather than a stolen or AI-generated one. No specific model or vendor was chosen for this in the discussion — it remains a placeholder for "some biometric verification model," to be designed when it's actually prioritized.

---

## 4. Moderation Service (V1.1 — naming discrepancy, see note below)

**A discrepancy worth resolving before this gets built:** the section heading here says "V1.1," but the frozen design's explicit deferral list (§13) names the "NLP moderation service" as deferred to **V2**, in the same list as the LLM profile builder and ML catfish verification. The architecture for moderation (the service, its Kafka topics, the ban flow) was fully designed in the original technical specification and is included below in full — but per the currently frozen scope, it is **not** part of what gets built first alongside the matchmaking/chat core. If the intent is genuinely to ship this sooner than the other V2 items (hence "V1.1" rather than "V2"), that's a legitimate scope call to make, but it should be made explicitly and reflected back into the frozen design's deferral list, rather than left as an implicit contradiction between two documents.

### 4.1 Dictionary-based filtering

The first pass of the moderation pipeline is a high-speed dictionary/blacklist check using the **Aho-Corasick algorithm** — a string-matching algorithm capable of checking a message against a large set of blacklisted terms in a single O(n) pass over the message, rather than running a separate substring search per blacklisted term. This is the "fast pass": cheap, deterministic, and catches severe/obvious violations (slurs, explicit blacklisted terms) before any heavier model is invoked.

### 4.2 DistilBERT toxicity detection

Messages that pass the dictionary check move to a "deep pass": a lightweight NLP toxicity classifier, specifically named as a **fine-tuned DistilBERT model**, to catch nuanced harassment, aggressive behavior, or inappropriate contextual requests that a keyword list would miss entirely (e.g., harassment that uses no blacklisted words at all).

### 4.3 User banning flow

Both checks run **asynchronously**, off the `chat-moderation-stream` Kafka topic — a copy of every message the Chat Engine sends is also dropped onto this topic, so moderation never adds latency to message delivery itself (the recipient already has the message before moderation even looks at it).

1. Chat Engine writes every message to Cassandra, delivers it to the recipient, **and** publishes a copy to `chat-moderation-stream`.
2. Moderation & Safety consumes the stream, runs the dictionary pass, then (if it passes) the DistilBERT pass.
3. If a message crosses the toxicity threshold, Moderation & Safety publishes a `user-flagged` event (referred to as `HarassmentFlaggedEvent` in early planning, `user-flagged` in the finalized topic list).
4. **Two consumers act on the same event:**
   - **User & Profile Core** consumes it, bans the user in PostgreSQL, and sets `is_verified = false`.
   - **Real-Time Chat Engine** consumes it (relayed via Redis Pub/Sub to whichever instance holds the offending user's live connection) and forcibly terminates their WebSocket, with a safety notification shown to the other party.

Because this whole pipeline is asynchronous via Kafka, the Chat Engine itself stays purely focused on high-speed message routing — it never blocks on, or waits for, a moderation verdict.

---

## 5. Session & Penalties

### 5.1 Rejection cooldown rules

**The core deviation from the original spec, worth restating precisely:** the original technical specification set `cooldown_until` on **both** users whenever either one rejected the match. The frozen design reverses this — **only the rejecting party pays a cooldown; the rejected party pays nothing and may requeue immediately.** The reasoning: penalizing someone for a decision they didn't make was punishing the wrong person, and since ghosting is already separately and progressively penalized (§5.2), there's no remaining case for a symmetric cooldown.

| Event | Who pays | Cooldown |
|---|---|---|
| Explicit reject, early | Rejecter only | 24h |
| Explicit reject, ≥25 messages **and** ≥2h elapsed | Nobody | None |
| Explicit reject, ≥24h elapsed | Nobody | None |

**Why the 25-message rule additionally needs the 2-hour floor:** without the time floor, the optimal (and clearly unintended) strategy would be: match → immediately fire 13 throwaway messages to cross the count threshold → reject for free → requeue instantly. That inverts the entire purpose of the cooldown mechanic, making rapid churn *cheaper* than an honest early rejection. The 2-hour floor is unfakeable without actually waiting, which is precisely why it's there alongside the message count rather than instead of it.

**Implementation note carried over from the frozen design:** the Kafka `match-rejected` consumer must carry the identity of the *rejecter specifically*, not just the pair — otherwise Spring Boot has no way to know which of the two users the cooldown should actually apply to.

### 5.2 Ghost escalation (24h → 48h → 72h)

Leaving without formally rejecting is handled as a separate, progressively-penalized category:

| Event | Who pays | Cooldown |
|---|---|---|
| Ghost — 1st in 30 days | Ghost only | 24h |
| Ghost — 2nd in 30 days | Ghost only | 48h |
| Ghost — 3rd+ in 30 days | Ghost only | 72h (capped — doesn't keep escalating past this) |
| Mutual 72h auto-expiry, both silent | Nobody | None (increments `ghost_count` for both) |

This requires two schema additions on `users`: `ghost_count INT` and `ghost_window_start TIMESTAMPTZ`, so the 30-day escalation window can actually be tracked and reset.

**What counts as "ghosting" in the first place** is defined by a silence threshold, scaled by how engaged the conversation already was:

| Messages exchanged | Partner must be silent for |
|---|---|
| < 10 | 30 minutes |
| ≥ 10 | 6 hours |

Two subtleties govern exactly when this threshold is measured and who's allowed to act on it:

- **The anchor.** The silence clock is measured from the *partner's* last message — or, if the partner has never sent one at all, from **session creation**. This second case matters specifically for overnight matches, which are created while both users are asleep (see §5.3).
- **The tie-break.** A user may only invoke the "leave now" ghost-exit button if their **own** last message is more recent than the other party's. Without this rule, whoever happens to open the app first after a period of mutual silence could unilaterally declare the *other* person the ghost — turning "who files first" into an exploitable strategy.
- **The zero-message exception.** If neither party has ever sent a single message, there's nothing for the tie-break rule to compare, so it's explicitly treated as undefined territory rather than forced through the normal rule: either party may end the session once the silence threshold has passed, and **neither is penalized** — mutual silence from the very start is a non-start, not a ghosting, and increments `ghost_count` for neither person.

### 5.3 Free exit conditions

"Free exit" here means any path out of a session that carries **no cooldown at all** for the person who initiated it — collecting the relevant rules from §5.1 and §5.2 in one place, since they're scattered across different tables above:

- Rejecting after ≥25 messages **and** ≥2 hours elapsed.
- Rejecting after ≥24 hours elapsed, regardless of message count.
- Being the *rejected* party in any rejection, at any point (never penalized).
- Being the party left behind by a ghost (never penalized — only the ghost pays).
- Ending a session during the mutual 72-hour auto-expiry when both parties were silent (no penalty for either side, though `ghost_count` still increments for both — this is the one "free" exit that still leaves a mark, just an evenly-shared one).
- Ending an overnight-match session inside its 6-hour grace window (see below) when nobody has spoken — a mutual non-start, penalty-free for both, with **no** `ghost_count` increment at all (unlike the general mutual-expiry case above).

**The overnight-specific grace window.** Both users in an overnight-batch match are asleep at the moment their session is created (~4 AM). Applying the standard silence-anchor rule (measured from session creation when nobody has messaged) unmodified would mean that by 8 AM, either party could invoke a ghost-exit on someone who simply hasn't woken up yet — clearly not the intended behavior. The fix: overnight sessions get a **grace window of creation + 6 hours**, during which no ghost penalty applies at all, regardless of silence duration. This window was chosen specifically because it needs no timezone handling — the alternative ("10 AM local time for the user") would require the batch to know and store each user's local offset and somehow reconcile two different offsets for a single pair, for a boundary that's arbitrary either way. A flat 6-hour window from a 4 AM batch conveniently lands at 10 AM anyway, without any of that complexity.

**A side effect worth flagging explicitly:** the 48-hour forced-reveal clock and the 72-hour cleanup clock both start counting from the moment of session creation (4 AM for overnight matches), not from when either user first actually opens the session. A user who doesn't open an overnight match until 8 AM has already silently burned 4 hours off both of those clocks before they even see it. This is described as an accepted trade-off, not an oversight — but it does mean the *effective* decision window for an overnight match is shorter than it appears at first glance, and is worth being upfront about if this ever surprises a user.

---

*This document reflects the complete state of profile creation, verification, moderation, and penalty design as discussed across this thread, including flagged deferrals, an unresolved naming/scope discrepancy (§4), and one flagged event-flow inconsistency between the original spec and later simplification (§2.3).*

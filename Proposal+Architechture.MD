# System Architecture & Technical Specification: Real-Time Blind Matchmaking Platform

## 1. Executive Summary

This document outlines the architecture for a synchronous, real-time blind dating application. Users are matched based on multidimensional trait vectors (Music, Books, Travel, Chat Style) and placed into an anonymous chat room. Profiles (photos, names, detailed bios) remain locked until an interaction threshold is reached, at which point users are prompted to mutually reveal. Rejecting a match triggers a strict 24-hour cooldown penalty enforced by the client.

The system utilizes a polyglot microservices architecture designed for zero-database matchmaking, geo-spatial sharding, asynchronous AI moderation, and high-concurrency WebSocket connections.

---

## 2. Microservices Topology

The system is decomposed to isolate I/O-bound tasks (API requests, LLM processing) from CPU-bound tasks (vector mathematics, WebSocket routing).

| Service                        | Technology Stack        | Primary Responsibilities                                                                                                                                    |
|:------------------------------ |:----------------------- |:----------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **1. API Gateway**             | Spring Cloud Gateway    | Client entry point, JWT authentication, rate limiting, and blocking requests if a user is under an active cooldown.                                         |
| **2. User & Profile Core**     | Spring Boot (Java)      | Manual profile CRUD, fetching vectors from PostgreSQL, dispatching matchmaking requests, and handling the Anti-Catfish verification stub.                   |
| **3. AI Profile Builder (V2)** | Python (FastAPI)        | Ad-hoc premium service. Manages LLM multi-turn onboarding, dynamic entity extraction (via Pydantic), and subjective text embedding generation.              |
| **4. Spatial Pooling Service** | Golang                  | Stateless ingestion service. Converts user GPS coordinates to Uber H3 indices and pushes self-contained payloads into Redis queues.                         |
| **5. Matching Engine**         | Golang                  | Background worker pool. Polls Redis queues, computes in-memory $O(N^2)$ dynamic vector similarity, handles H3 hierarchical roll-up, and emits match events. |
| **6. Real-Time Chat Engine**   | Golang                  | High-concurrency WebSocket server. Streams messages to Cassandra, manages the "Reveal" state machine, and publishes chat telemetry for analytics.           |
| **7. Moderation & Safety**     | Python (FastAPI/Celery) | Asynchronously consumes chat streams from Kafka. Executes high-speed dictionary/regex filtering and NLP toxicity classification to detect harassment.       |

---

## 3. Data Architecture & Storage Strategy

### A. PostgreSQL (The Source of Truth)

Stores permanent user data, dynamic profile fields, and multidimensional vectors. It **does not** store real-time location (H3 indices), ensuring the DB is not bogged down by ephemeral state updates.

* **`users` Table:**
  * `user_id` (UUID, PK)
  * `gender`, `target_gender`, `age` (Indexed for Layer 1 hard filters)
  * `is_verified` (Boolean for catfish prevention stub)
  * `cooldown_until` (Timestamp; passed to client on login to disable matchmaking UI)
  * `profile_attributes` (JSONB; unstructured strings for UI rendering)
* **`user_vectors` Table:**
  * `user_id` (UUID, FK)
  * `music_vector`, `books_vector`, `travel_vector`, `cinema_vector` (`vector` types via `pgvector`)
  * `own_chat_style_vector` (Derived from user's telemetry: verbosity, sentiment, response time)
  * `preferred_chat_style_vector` (Rolling average of partners the user has previously accepted)

### B. Apache Cassandra (Chat Log Persistence)

Stores high-throughput, write-heavy chat streams.

* **Partitioning:** Data is partitioned by `match_id` to optimize sequential reads for chat history, clustered by `message_timestamp`.

### C. Redis (Zero-DB Matchmaking State)

To achieve extreme matchmaking throughput, the system uses **Zero-Database Matchmaking**. When a user requests a match, the Spring Boot core fetches their vectors from PostgreSQL and sends a self-contained JSON payload to the Golang Pooling Service, which drops it into a Redis Sorted Set (`ZSET`).

* **Key Format:** `queue:h3:<resolution>:<hex_id>`
* **Score:** `unix_timestamp_joined` (prioritizes oldest waiters)
* **Value Payload:**
  
  ```json
  {
    "user_id": "uuid",
    "gender": "M",
    "target": "F",
    "vectors": {
      "music": [0.1, 0.4, 0.7],
      "books": [0.8, 0.2, 0.1],
      "travel": [0.5, 0.9, 0.3],
      "chat_style": [0.3, 0.1, 0.6]
    }
  }
  ```

### D. Apache Kafka (Event Bus)

Decouples heavy processing from real-time paths.

* **Topics:** 
  * `match-created`: Consumed by Chat Engine to open WebSockets.
  * `match-rejected`: Consumed by Spring Boot to trigger 24-hour cooldown updates.
  * `chat-telemetry`: Consumed by Spring Boot to asynchronously update chat style vectors.
  * `chat-moderation-stream`: Carries every raw message payload for asynchronous NLP analysis.
  * `user-flagged`: Emitted when harassment is detected.

---

## 4. Matchmaking Algorithm & Logic

### 4.1. Spatial Pooling & Hierarchical Roll-Up

1. **Ingestion:** User GPS is converted to an H3 Resolution 8 hex ID (~0.7 km²). The payload is added to the corresponding Redis queue.
2. **Worker Loop:** The Golang Matching Engine polls active queues.
3. **Roll-Up:** If a user remains unmatched past a configured time window (e.g., 30 seconds), the engine automatically shifts them to the parent H3 Resolution 7 queue (~5 km²) and slightly lowers the acceptable similarity threshold, ensuring isolated users still find matches.

### 4.2. Dynamic Weight Normalization (Handling Missing Data)

Users are not penalized if they skip a profile section (e.g., neither user filled out "Books"). The system dynamically re-weights the active matrices based on shared data.

Let $K$ be the set of all vector categories (music, books, travel, etc.), each with a baseline weight $w_k$ where $\sum w_k = 1.0$.
Let $I_k$ be an indicator variable where $I_k = 1$ if **both** users have data for category $k$, and $I_k = 0$ if either user is missing it.

The dynamic hybrid score is computed in-memory by the Golang worker as:

$$ \text{Match Score}(A, B) = \frac{\sum_{k \in K} I_k \cdot w_k \cdot \text{CosineSim}(\mathbf{V}_k^A, \mathbf{V}_k^B)}{\sum_{k \in K} I_k \cdot w_k} $$

*Note: The Chat Style vectors use a dual-sided preference calculation: averaging how A's style fits B's preference, and how B's style fits A's preference.*

### 4.3. Concurrency Limits

Because vector math is executed in-memory via goroutines, the time complexity per hex is $O(N^2)$. A single worker thread handles up to ~5,000 active users in a single hex queue (yielding ~12.5M comparisons) in approximately 1 second. The worker pool scales horizontally to evaluate hundreds of active hexes concurrently.

---

## 5. End-to-End System Workflows

### Flow 1: Profile Creation & Verification

* **V1 (Standard):** Mobile client POSTs form data to Spring Boot -> Spring Boot vectorizes static traits -> Writes to PostgreSQL. Hits the verification stub, setting `is_verified = true`.
* **V2 (Premium AI):** Mobile client establishes a session with the FastAPI service -> LLM conducts a conversational interview -> Pydantic enforces schema extraction -> FastAPI generates subjective embeddings -> Forwards final payload to Spring Boot for DB persistence.

### Flow 2: Blind Chat, Analytics, and Moderation

* Match is identified by Golang Engine -> Engine pops users from Redis and fires `match-created` to Kafka.
* Golang Chat Service opens WebSocket room for both clients.
* **Persistence:** Every message is written to Cassandra.
* **Telemetry:** Chat Service extracts metadata (length, response delay, emoji count) and fires events to `chat-telemetry`. Spring Boot consumes this to update the users' `own_chat_style` vectors.
* **Asynchronous Moderation:** A parallel Kafka consumer (Python Moderation Service) evaluates the `chat-moderation-stream`. It applies a multi-layered check: a high-speed dictionary filter followed by an NLP toxicity model. If harassment is detected, a `user-flagged` event is published. Spring Boot bans the user in PostgreSQL, and the Golang Chat Service forcibly terminates the WebSocket connection.

### Flow 3: The Reveal & Cooldown Penalty

* The Chat Service tracks the interaction index (e.g., 25 total messages exchanged).
* Upon threshold, the server broadcasts `REVEAL_PROMPT`.
* **If Mutual Accept:** Full profiles/photos are unlocked over the socket. Both users' `preferred_chat_style_vector` attributes are recalibrated to include the accepted partner's style.
* **If Single/Mutual Reject:** WebSocket terminates. A `match-rejected` event is fired. Spring Boot sets `cooldown_until = NOW() + 24H` for both users in PostgreSQL. The client app observes this timestamp and disables the matchmaking UI.

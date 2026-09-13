# Chat Engine — Integration Reference

A Go service that hosts two-person chat rooms over WebSocket and persists every message to
Cassandra. This is what another service needs to know to call it.

| | |
|---|---|
| Module | `chat_service` |
| Transport | HTTP + WebSocket |
| Storage | Cassandra, keyspace `chat` |
| Capacity | 2 sockets per room |
| Room lifetime | 1 hour, then swept |
| Auth | **none yet** |

---

## The model

Three things share one `room_id`, and calling code gets confused if it conflates them:

| Concept | Lives in | Lifetime | Ends when |
|---|---|---|---|
| **room** | Cassandra `rooms` | 1 hour from creation | The sweeper deletes it |
| **session** | Server memory | While someone is connected | The last socket closes |
| **transcript** | Cassandra `messages` | Indefinite | Never — survives expiry |

**Both users disconnecting does not end the conversation.** The in-memory session is released,
but the room is rebuilt from Cassandra the moment someone reconnects — with their read position
intact. Only the 1-hour TTL ends a room for good, after which joining returns `410` while the
transcript stays readable.

---

## HTTP API

### `POST /rooms`

Mints a room and records it in Cassandra so it survives a process restart. Takes no body.

```
$ curl -X POST http://chat:8080/rooms

201 Created
{"room_id": "e27aa36c-8caa-4699-8e4e-a8096f99e8c3"}
```

Hand that `room_id` to both matched users. It is the only key they need — and, today, the only
thing protecting the conversation.

### `GET /ws/{room_id}?user_id={id}`

Upgrades to a WebSocket and seats the caller in the room. `user_id` is required and must be
**stable across reconnects** — it is the key the server uses to look up how far this person had
read.

| Status | Meaning | What the caller should do |
|---|---|---|
| `101` | Connected | Begin reading frames |
| `400` | `user_id` missing | Fix the request |
| `404` | No such room | Room was never created |
| `409` | Both seats taken | Do not retry — someone else is in it |
| `410` | Room expired | Match is over; read the transcript instead |
| `500` | Cassandra unreachable | Retry with backoff |

> A `101` is not yet a guaranteed seat. The capacity check runs before the upgrade, so a
> connection that loses the race is accepted and then closed with `1008 room is full`.
> **Always handle `onclose`.**

### `GET /conversations/{room_id}?limit=200`

The stored transcript, oldest first, plus each participant's read position. Works for expired
rooms.

```json
{
  "room_id": "e27aa36c-…",
  "count": 2,
  "messages": [
    { "from": "alice", "body": "kind of blue. not negotiable",
      "attachment": null, "ts": 1789051241411,
      "sent_at": "2026-09-10T14:40:41.411Z" }
  ],
  "read_receipts": [
    { "user_id": "bob", "last_read_ts": 1789051241711,
      "last_read_at": "2026-09-10T14:40:41.711Z" }
  ],
  "room_is_active": true,
  "connected_now": 2
}
```

`room_is_active` means a session exists in memory; `connected_now` is how many sockets are open
right now (0–2).

### `GET /`

A built-in transcript viewer. Paste a room ID, or deep-link with `/?room={id}`. Renders the
conversation with attachments, an unread divider and read receipts, and can auto-refresh every
2 seconds. Useful for debugging; **do not expose it publicly** — it has no access control.

---

## WebSocket protocol

Every frame is a JSON object. A raw string is rejected, not relayed — the server replies to the
sender with an `error` frame rather than dropping it silently.

### Client → server

| Purpose | Frame |
|---|---|
| Send text | `{"body": "hey, we matched"}` |
| Send media | `{"body": "this one", "attachment": {"type": "image", "url": "https://…", "mime_type": "image/jpeg"}}` |
| Mark read | `{"type": "read", "read_ts": 1789051241711}` |

`type` is only needed for read receipts; anything else is treated as a message. A message needs
a `body`, an `attachment`, or both — never neither. `attachment.type` must be `image` or
`video`, and `url` must be non-empty.

### Server → client

| Type | Frame | When |
|---|---|---|
| `message` | `{"type":"message","from":"alice","body":"…","attachment":null,"ts":1789051241411}` | The peer sent something — or it is being replayed from your backlog |
| `read` | `{"type":"read","from":"bob","read_ts":1789051241711}` | The peer read up to that point — render "seen" |
| `system` | `{"type":"system","event":"peer_joined","clients":2}` | Someone joined or left. `event` is `peer_joined` or `peer_left` |
| `error` | `{"type":"error","error":"empty message","detail":"provide a body, an attachment, or both"}` | Your frame was rejected. Sent only to you |

> **Backlog frames are indistinguishable from live ones** — both arrive as `message`. They always
> precede live traffic, and they include messages you sent yourself. Deduplicate on `ts`, and
> check `from` before rendering a message as incoming.

### Close codes

| Code | Reason | Meaning |
|---|---|---|
| `1008` | `room is full` | Lost the race for the second seat. Do not reconnect |
| `1000` | `room expired` | The room passed its TTL mid-conversation. Reconnecting returns `410` |

### Keepalive

The server pings every **54s** and drops a client that has not ponged within **60s**. Browser
WebSockets pong automatically; native clients must answer. Max inbound frame is **4 KB**, which
is why attachments are URLs rather than bytes.

---

## What happens on connect

Steps 2 and 4 are where a reconnecting user gets their history back.

1. **Identity check** — the `user_id` query param is read. No transformation, no validation
   against any user service. `400` if absent.
2. **Room resolution** — if a live session exists it is used. Otherwise Cassandra is consulted
   and a dormant room is revived in memory. `404` if never created, `410` if past its TTL.
3. **Capacity** — a room admits two sockets. The cap counts *connections*, not people.
   `409` if both seats are taken.
4. **Backlog assembly** — the user's last read timestamp is looked up, then every message sent
   after it, capped at 200, is serialised into frames.
5. **Upgrade and queue** — the socket is upgraded, and the backlog is queued *before* the client
   joins the room. This is what guarantees history always arrives ahead of live messages.
6. **Live** — read and write pumps start. Inbound messages relay to the peer first, then persist
   to Cassandra.

---

## Calling it from another service

### Matching engine — open a room for a new match

On a `match-created` event, mint the room and put the ID in the payload both clients receive.

```go
resp, err := http.Post(chatBase+"/rooms", "application/json", nil)
// → {"room_id": "…"}  — store it on the match record
// Rooms are swept 1h after creation, so create at match time, not earlier.
```

### Client app — connect and stay in sync

```js
const ws = new WebSocket(
  `wss://chat.example/ws/${roomId}?user_id=${encodeURIComponent(userId)}`
);

ws.onmessage = (e) => {
  const f = JSON.parse(e.data);
  switch (f.type) {
    case "message": render(f); break;          // backlog and live both land here
    case "read":    markSeen(f.read_ts); break;
    case "system":  setPresence(f.event); break;
    case "error":   console.warn(f.error, f.detail); break;
  }
};

ws.onclose = (e) => {
  if (e.code === 1008) return;                 // room full — do not retry
  if (e.reason === "room expired") return endMatch();
  reconnectWithBackoff();                      // backlog replays automatically
};

// Send — must be a JSON object, not a bare string
ws.send(JSON.stringify({ body: "hey there" }));

// Report progress, or the whole conversation replays on reconnect
ws.send(JSON.stringify({ type: "read", read_ts: lastVisibleTs }));
```

> **A client that never sends a read receipt replays its entire history on every reconnect.**
> Send one whenever messages become visible.

### User & profile core — read a transcript

```
GET /conversations/{roomId}?limit=200
```

Works after expiry. Returns messages plus read receipts; `connected_now` tells you whether
anyone is in the room right now.

### Media uploads — not handled here

This service stores an attachment's **URL, type and MIME only**; it never receives or serves
bytes. Upload to object storage first (a presigned `PUT`), then send the resulting URL in the
message frame. The 4 KB frame cap makes any other approach impossible.

---

## Running it

| Variable | Default | Purpose |
|---|---|---|
| `PORT` | `8080` | HTTP listen port |
| `CASSANDRA_HOSTS` | `localhost:9042` | Comma-separated contact points |
| `CASSANDRA_KEYSPACE` | `chat` | Must already exist — the service creates tables, not the keyspace |
| `ROOM_TTL` | `1h` | Age at which a room is swept, active or not |
| `ROOM_SWEEP_INTERVAL` | `5m` | How often the sweeper runs |

```sql
-- one-time, outside the service
CREATE KEYSPACE IF NOT EXISTS chat
  WITH replication = {'class':'SimpleStrategy','replication_factor':1};

-- created automatically at startup
rooms         (room_id PK, created_at)
messages      (room_id, message_id timeuuid, from_client, body, attachment_*)
                 PRIMARY KEY (room_id, message_id)
attachments   (room_id, message_id timeuuid, from_client, type, url, mime_type)
                 PRIMARY KEY (room_id, message_id)
read_receipts (room_id, user_id, last_read_ts)
                 PRIMARY KEY (room_id, user_id)
```

Everything partitions on `room_id` and clusters by a timeuuid derived from the message's own
`ts` — so a client's `read_ts` compares exactly against stored ordering, and a conversation reads
sequentially off one partition. Attachments are written to both `messages` and `attachments` in
a logged batch; Cassandra has no joins, so the inline copy keeps a transcript fetch to one query.

---

## Before you depend on this

Known gaps, worst first. Each one is something an integrating team will otherwise discover in
production.

### Blocker — anyone can be anyone

`user_id` is a self-asserted query parameter. Passing someone else's ID joins as them and replays
their unread history. `/conversations` has no auth at all — a room ID is the only secret.
Terminate JWT at the gateway and pass a verified identity before this handles real users.

### Blocker — single instance only

Sessions live in process memory. Two replicas behind a load balancer put the two matched users in
different processes: they never see each other, and each replica independently believes the room
has space. Run one instance, or add cross-instance fanout first.

### The cap counts sockets, not people

One user on a phone and a laptop occupies both seats and locks their match out. A refresh before
the old socket times out can do the same.

### `read_ts` is trusted verbatim

It is stored unvalidated. A client sending a far-future value permanently suppresses its own
backlog — every reconnect returns nothing, silently.

### Backlog truncates at 200

A user away for a long conversation loses the oldest messages, with no cursor and no indication
it happened. Fall back to `/conversations` for full history.

### Delivery is best-effort

If a client's 16-frame queue fills, messages are dropped rather than queued or the socket closed.
Persistence failures are logged but not retried, so a message can be delivered live yet missing
from history.

### The sweeper forgets on restart

Pending expiries are held in an in-memory heap. Rooms created before a restart are never swept and
stay joinable indefinitely. A Cassandra `TTL` on the `rooms` row would make expiry durable.

---

## Source map

| File | Responsibility |
|---|---|
| `main.go` | Config, Cassandra connection, routes, sweeper startup |
| `internal/chat/hub.go` | Room registry — creation, revival, release |
| `internal/chat/handler.go` | HTTP edge — request validation, status codes, upgrade |
| `internal/chat/room.go` | Relay and the two-client capacity rule |
| `internal/chat/client.go` | Per-socket read/write pumps, keepalive |
| `internal/chat/message.go` | Wire formats |
| `internal/chat/store.go` | Cassandra reads and writes |
| `internal/chat/expiry.go` | TTL heap and sweep worker |
| `internal/chat/viewer.html` | Transcript viewer served at `/` |

No automated test suite exists yet — behaviour described here was verified manually.

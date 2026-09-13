"""Redis Streams job queue with consumer groups.

Streams rather than a list or pub/sub, and rather than Celery:

* A LIST (`BRPOP`) loses the job if the worker dies after popping. There is no
  acknowledgement and no way to find work that was taken but never finished.
* Pub/sub drops anything published while no consumer is listening, which makes
  a deploy lose every job in flight.
* Celery brings a broker abstraction, a result backend and its own operational
  surface to provide what consumer groups already give here. The architecture
  doc's §5.4 already chose Streams for launch and Kafka for later, behind one
  interface.

Consumer groups give at-least-once delivery, explicit `XACK`, a pending-entries
list for work that was delivered but never acknowledged, and `XAUTOCLAIM` to
take it back from a consumer that died holding it.
"""

from __future__ import annotations

import json
import logging
import uuid
from dataclasses import dataclass

from redis.asyncio import Redis
from redis.exceptions import ResponseError

logger = logging.getLogger(__name__)


@dataclass(frozen=True)
class Job:
    """One unit of work, as handed to a worker.

    Carries a *reference* to content, never the content itself. Profile content
    includes images; a stream entry holding several megabytes of base64 would
    bloat Redis memory, slow every replay, and make the pending-entries list
    expensive to inspect. The queue moves pointers; the content store holds
    bytes.
    """

    #: Stream entry ID, e.g. "1726250000000-0". The handle for ack and claim.
    id: str
    user_id: str
    content_id: str

    #: How many times this entry has been delivered. 1 on first receipt.
    #: Above one means a previous consumer took it and never acknowledged —
    #: either it crashed or the job is poisonous, and the dead-letter threshold
    #: is what distinguishes those over time.
    delivery_count: int = 1


class JobQueue:
    def __init__(
        self,
        redis: Redis,
        *,
        stream: str,
        group: str,
        dead_stream: str,
        max_deliveries: int = 5,
    ) -> None:
        self._redis = redis
        self._stream = stream
        self._group = group
        self._dead = dead_stream
        self._max_deliveries = max_deliveries

    async def ensure_group(self) -> None:
        """Create the consumer group, tolerating one that already exists.

        `mkstream=True` matters: without it the first call fails when the
        stream has never been written to, so a fresh deployment cannot start a
        worker until a producer happens to run first.

        Starting at id="0" rather than "$" so a group created after entries
        already exist still sees them. "$" means "only what arrives from now
        on", which silently skips any backlog accumulated before the worker
        first came up.
        """
        try:
            await self._redis.xgroup_create(
                name=self._stream, groupname=self._group, id="0", mkstream=True
            )
            logger.info("created consumer group %s on %s", self._group, self._stream)
        except ResponseError as exc:
            if "BUSYGROUP" not in str(exc):
                raise
            # Already exists. Normal on every start after the first.

    async def publish(self, user_id: str, content_id: str) -> str:
        """Enqueue a job. Returns the stream entry ID."""
        entry_id = await self._redis.xadd(
            self._stream,
            {"user_id": user_id, "content_id": content_id},
        )
        logger.debug("published %s for user %s", entry_id, user_id)
        return entry_id

    async def consume(
        self, consumer: str, *, count: int = 1, block_ms: int = 5000
    ) -> list[Job]:
        """Claim new entries for this consumer.

        ">" means "entries never delivered to this group". Entries already
        delivered but unacknowledged are not returned here — those are
        recovered by `reclaim`, deliberately kept separate so that a poisonous
        job cannot starve fresh work by being retried on every poll.
        """
        response = await self._redis.xreadgroup(
            groupname=self._group,
            consumername=consumer,
            streams={self._stream: ">"},
            count=count,
            block=block_ms,
        )
        if not response:
            return []

        jobs = []
        for _stream, entries in response:
            for entry_id, fields in entries:
                jobs.append(
                    Job(
                        id=entry_id,
                        user_id=fields["user_id"],
                        content_id=fields["content_id"],
                    )
                )
        return jobs

    async def reclaim(
        self, consumer: str, *, min_idle_ms: int = 60_000, count: int = 10
    ) -> list[Job]:
        """Take back entries abandoned by a consumer that stopped.

        A worker killed mid-job leaves its entry in the pending list forever —
        it was delivered, so no other consumer will see it through `consume`,
        and it was never acknowledged, so it is not done either. Without this
        call that work is simply lost, which is the failure mode people
        discover only after a deploy.

        Entries past `max_deliveries` are dead-lettered here rather than
        reclaimed again: repeated delivery without acknowledgement is the
        signature of a job that kills its worker, and retrying it forever
        consumes a worker slot permanently.
        """
        _cursor, entries, _deleted = await self._redis.xautoclaim(
            name=self._stream,
            groupname=self._group,
            consumername=consumer,
            min_idle_time=min_idle_ms,
            count=count,
        )

        jobs = []
        for entry_id, fields in entries:
            delivered = await self._delivery_count(entry_id)
            job = Job(
                id=entry_id,
                user_id=fields["user_id"],
                content_id=fields["content_id"],
                delivery_count=delivered,
            )
            if delivered > self._max_deliveries:
                await self.dead_letter(job, reason="max deliveries exceeded")
                continue
            jobs.append(job)
        return jobs

    async def _delivery_count(self, entry_id: str) -> int:
        pending = await self._redis.xpending_range(
            name=self._stream,
            groupname=self._group,
            min=entry_id,
            max=entry_id,
            count=1,
        )
        return pending[0]["times_delivered"] if pending else 1

    async def ack(self, job: Job) -> None:
        """Mark a job done.

        Acknowledge only after the work is durable. Acking first turns any
        crash mid-job into silent data loss; acking last means a crash causes a
        redelivery, which is why handlers must be idempotent.
        """
        await self._redis.xack(self._stream, self._group, job.id)

    async def dead_letter(self, job: Job, *, reason: str) -> None:
        """Park a job that cannot be completed, and stop redelivering it.

        Written to a separate stream rather than deleted: a job that fails
        repeatedly is evidence about a bug, and discarding it destroys the only
        record of what the input was.
        """
        await self._redis.xadd(
            self._dead,
            {
                "user_id": job.user_id,
                "content_id": job.content_id,
                "original_id": job.id,
                "delivery_count": str(job.delivery_count),
                "reason": reason,
            },
        )
        await self._redis.xack(self._stream, self._group, job.id)
        logger.warning(
            "dead-lettered job %s for user %s after %d deliveries: %s",
            job.id,
            job.user_id,
            job.delivery_count,
            reason,
        )

    async def depth(self) -> dict[str, int]:
        """Queue size, work in flight, and parked failures. Feeds metrics."""
        pending = await self._redis.xpending(self._stream, self._group)
        return {
            "stream_length": await self._redis.xlen(self._stream),
            "in_flight": pending["pending"] if pending else 0,
            "dead": await self._redis.xlen(self._dead),
        }


def new_consumer_name(prefix: str = "worker") -> str:
    """A name unique to this process.

    Consumer names are the key Redis uses to track who holds which pending
    entry. Two processes sharing a name each believe the other's in-flight work
    is their own, and `reclaim` then steals jobs from a healthy peer.
    """
    return f"{prefix}-{uuid.uuid4().hex[:8]}"

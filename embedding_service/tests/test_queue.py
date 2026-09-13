"""Job queue tests against fakeredis. No Docker, no live Redis."""

from __future__ import annotations

import asyncio

import fakeredis.aioredis
import pytest

from app.jobs.queue import Job, JobQueue, new_consumer_name

STREAM = "test.content"
GROUP = "testers"
DEAD = "test.content.dead"


def make_queue(redis, **kwargs) -> JobQueue:
    return JobQueue(
        redis, stream=STREAM, group=GROUP, dead_stream=DEAD, **kwargs
    )


def run(coro):
    return asyncio.run(coro)


def test_publish_consume_ack_round_trip():
    async def go():
        r = fakeredis.aioredis.FakeRedis(decode_responses=True)
        q = make_queue(r)
        await q.ensure_group()

        await q.publish("user-1", "content-1")
        jobs = await q.consume("w1", block_ms=10)

        assert len(jobs) == 1
        assert jobs[0].user_id == "user-1"
        assert jobs[0].content_id == "content-1"

        await q.ack(jobs[0])
        depth = await q.depth()
        assert depth["in_flight"] == 0

    run(go())


def test_ensure_group_is_idempotent():
    """Called on every worker start, so the second call must not raise."""

    async def go():
        r = fakeredis.aioredis.FakeRedis(decode_responses=True)
        q = make_queue(r)
        await q.ensure_group()
        await q.ensure_group()

    run(go())


def test_group_created_after_publish_still_sees_the_backlog():
    """id="0" not "$" — a worker starting late must not skip existing work."""

    async def go():
        r = fakeredis.aioredis.FakeRedis(decode_responses=True)
        q = make_queue(r)

        await r.xadd(STREAM, {"user_id": "u", "content_id": "c"})
        await q.ensure_group()  # group created *after* the entry exists

        jobs = await q.consume("w1", block_ms=10)
        assert len(jobs) == 1

    run(go())


def test_unacked_job_is_not_redelivered_by_consume():
    """It is pending, not available. Recovery is reclaim's job, not consume's.

    This separation is what stops a poisonous job from starving fresh work by
    reappearing on every poll.
    """

    async def go():
        r = fakeredis.aioredis.FakeRedis(decode_responses=True)
        q = make_queue(r)
        await q.ensure_group()

        await q.publish("user-1", "content-1")
        first = await q.consume("w1", block_ms=10)
        assert len(first) == 1  # taken, never acked

        again = await q.consume("w2", block_ms=10)
        assert again == []

        depth = await q.depth()
        assert depth["in_flight"] == 1

    run(go())


def test_reclaim_recovers_work_from_a_dead_consumer():
    async def go():
        r = fakeredis.aioredis.FakeRedis(decode_responses=True)
        q = make_queue(r)
        await q.ensure_group()

        await q.publish("user-1", "content-1")
        await q.consume("dead-worker", block_ms=10)  # taken, then the worker dies

        # min_idle_ms=0: claim regardless of how long it has been idle.
        recovered = await q.reclaim("live-worker", min_idle_ms=0)

        assert len(recovered) == 1
        assert recovered[0].content_id == "content-1"
        assert recovered[0].delivery_count == 2

    run(go())


def test_job_is_dead_lettered_after_max_deliveries():
    async def go():
        r = fakeredis.aioredis.FakeRedis(decode_responses=True)
        q = make_queue(r, max_deliveries=2)
        await q.ensure_group()

        await q.publish("user-1", "content-1")
        await q.consume("w1", block_ms=10)

        # Each reclaim without an ack increments times_delivered.
        for _ in range(4):
            await q.reclaim("w2", min_idle_ms=0)

        depth = await q.depth()
        assert depth["dead"] == 1
        assert depth["in_flight"] == 0  # acked out of the pending list

        parked = await r.xrange(DEAD)
        assert parked[0][1]["content_id"] == "content-1"
        assert "max deliveries" in parked[0][1]["reason"]

    run(go())


def test_dead_letter_records_the_input_rather_than_discarding_it():
    async def go():
        r = fakeredis.aioredis.FakeRedis(decode_responses=True)
        q = make_queue(r)
        await q.ensure_group()

        job = Job(id="1-0", user_id="user-9", content_id="content-9", delivery_count=3)
        await q.dead_letter(job, reason="unreadable image")

        parked = await r.xrange(DEAD)
        assert len(parked) == 1
        fields = parked[0][1]
        assert fields["user_id"] == "user-9"
        assert fields["original_id"] == "1-0"
        assert fields["reason"] == "unreadable image"

    run(go())


def test_consumer_names_are_unique_per_process():
    """Two processes sharing a name would reclaim each other's live work."""
    assert new_consumer_name() != new_consumer_name()
    assert new_consumer_name("embedder").startswith("embedder-")

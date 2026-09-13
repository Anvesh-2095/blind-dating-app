"""Route tests: status-code mapping and response shape.

The pipeline and store are faked. What is under test is the HTTP contract the
profile service's queue worker depends on — in particular which failures are
retryable (503) and which are not (422), since a worker that retries a 422
forever is as broken as one that gives up on a 503.
"""

from __future__ import annotations

import pytest
from fastapi.testclient import TestClient

from app.domain.profile_embedding import ProfileEmbedding
from app.embeddings.model_client import ModelServiceError
from app.embeddings.pipeline import EmptyProfileError
from main import create_app

URL = "/v1/profiles/user-42/store_embeddings"

BODY = {
    "text": "I like quiet evenings.",
    "images": ["https://cdn.blinddate.app/a.jpg"],
    "movies": ["Arrival"],
    "songs": [{"title": "Numb", "artist": "Linkin Park"}],
}


def record(user_id="user-42", with_image=True) -> ProfileEmbedding:
    text = [1.0, 0.0, 0.0, 0.0]
    image = [0.0, 1.0, 0.0] if with_image else None
    return ProfileEmbedding(
        user_id=user_id,
        embedding=text + (image or [0.0, 0.0, 0.0]),
        text_embedding=text,
        image_embedding=image,
        text_model="fake-minilm",
        image_model="fake-clip" if with_image else None,
        song_count=1,
        songs_resolved=1,
        movie_count=1,
        movies_resolved=1,
        text_chunks=1,
        image_count=1,
        images_embedded=1 if with_image else 0,
        failures=[] if with_image else ["image not fetched: x"],
    )


class FakePipeline:
    def __init__(self, result=None, error: Exception | None = None):
        self.result = result
        self.error = error
        self.inputs = []

    async def run(self, user_id, inp):
        self.inputs.append((user_id, inp))
        if self.error:
            raise self.error
        return self.result


class FakeStore:
    def __init__(self, error: Exception | None = None):
        self.error = error
        self.stored = []

    async def upsert(self, rec):
        if self.error:
            raise self.error
        self.stored.append(rec)


class FakeRuntime:
    def __init__(self, pipeline=None, store=None, error: Exception | None = None):
        self.pipeline = pipeline
        self.store = store
        self.error = error

    async def get(self):
        if self.error:
            raise self.error
        return self.pipeline, self.store

    async def close(self):
        pass


def client_with(runtime) -> TestClient:
    app = create_app()
    # Not entering the TestClient context, so the lifespan does not run and
    # replace this with a real Runtime that would try to reach Postgres.
    app.state.runtime = runtime
    return TestClient(app)


def test_success_stores_once_and_returns_a_summary():
    store = FakeStore()
    pipeline = FakePipeline(result=record())
    resp = client_with(FakeRuntime(pipeline, store)).post(URL, json=BODY)

    assert resp.status_code == 200
    body = resp.json()
    assert body["user_id"] == "user-42"
    assert body["dim"] == 7
    assert body["text_dim"] == 4
    assert body["image_dim"] == 3
    assert body["has_image_embedding"] is True
    assert "embedding" not in body  # the vector is stored, not echoed
    assert len(store.stored) == 1


def test_songs_arrive_at_the_pipeline_as_title_artist_pairs():
    pipeline = FakePipeline(result=record())
    client_with(FakeRuntime(pipeline, FakeStore())).post(URL, json=BODY)

    user_id, inp = pipeline.inputs[0]
    assert user_id == "user-42"
    assert inp.songs == [("Numb", "Linkin Park")]
    assert inp.movies == ["Arrival"]


def test_missing_image_is_reported_not_hidden():
    pipeline = FakePipeline(result=record(with_image=False))
    resp = client_with(FakeRuntime(pipeline, FakeStore())).post(URL, json=BODY)

    assert resp.status_code == 200
    assert resp.json()["has_image_embedding"] is False
    assert resp.json()["failures"]


def test_empty_profile_is_422_not_retryable():
    pipeline = FakePipeline(error=EmptyProfileError("nothing to embed"))
    resp = client_with(FakeRuntime(pipeline, FakeStore())).post(URL, json={})
    assert resp.status_code == 422


def test_model_service_outage_is_503_retryable():
    pipeline = FakePipeline(error=ModelServiceError("unreachable"))
    resp = client_with(FakeRuntime(pipeline, FakeStore())).post(URL, json=BODY)
    assert resp.status_code == 503


def test_dependencies_unavailable_is_503():
    resp = client_with(FakeRuntime(error=RuntimeError("POSTGRES_DSN is unset"))).post(
        URL, json=BODY
    )
    assert resp.status_code == 503
    assert "POSTGRES_DSN" in resp.json()["detail"]


def test_storage_failure_is_503_so_the_worker_retries():
    """Computed but not stored is not done — acknowledging would lose it."""
    pipeline = FakePipeline(result=record())
    store = FakeStore(error=OSError("connection reset"))
    resp = client_with(FakeRuntime(pipeline, store)).post(URL, json=BODY)
    assert resp.status_code == 503


@pytest.mark.parametrize(
    "bad",
    [
        {"songs": [{"title": "Numb"}]},  # artist missing
        {"songs": [{"title": "", "artist": "X"}]},  # empty title
        {"images": ["x"] * 21},  # over the 20-image cap
    ],
)
def test_malformed_body_is_rejected_before_the_pipeline_runs(bad):
    pipeline = FakePipeline(result=record())
    resp = client_with(FakeRuntime(pipeline, FakeStore())).post(URL, json=bad)
    assert resp.status_code == 422
    assert pipeline.inputs == []

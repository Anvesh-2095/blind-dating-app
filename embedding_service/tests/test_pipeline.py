"""Pipeline tests with fake catalogues, encoder and fetcher. No network."""

from __future__ import annotations

import asyncio
import hashlib
import math

import pytest

from app.domain.movies import MovieMetadata
from app.domain.music import TrackMetadata
from app.embeddings.images import ImageFetchError
from app.embeddings.model_client import ModelServiceError
from app.embeddings.pipeline import EmptyProfileError, Pipeline, ProfileInput

TEXT_DIM = 4
IMAGE_DIM = 3


def fake_vector(seed: str, dim: int) -> list[float]:
    """Deterministic unit vector from a string, so tests are repeatable."""
    digest = hashlib.sha256(seed.encode()).digest()
    raw = [digest[i] / 255.0 + 0.01 for i in range(dim)]
    n = math.sqrt(sum(x * x for x in raw))
    return [x / n for x in raw]


class FakeMusic:
    def __init__(self, fail: bool = False):
        self.fail = fail

    async def lookup(self, tracks):
        if self.fail:
            raise RuntimeError("spotify down")
        return [
            TrackMetadata(
                query_title=t,
                query_artist=a,
                matched=True,
                title=t,
                artist=a,
                genres=("rock",),
            )
            for t, a in tracks
        ]


class FakeMovies:
    async def lookup(self, titles):
        return [
            MovieMetadata(query_title=t, matched=True, title=t, genres=("Drama",))
            for t in titles
        ]


class FakeModels:
    def __init__(self, reject_marker: str | None = None):
        self.text_calls = 0
        self.image_calls = 0
        self.reject_marker = reject_marker

    async def embed_text(self, texts):
        self.text_calls += 1
        return [fake_vector(t, TEXT_DIM) for t in texts], "fake-minilm"

    async def embed_images(self, images):
        self.image_calls += 1
        # Mirrors model_service: one unreadable image fails the whole batch.
        if self.reject_marker and any(self.reject_marker in i for i in images):
            raise ModelServiceError("model_service rejected input: bad image")
        return [fake_vector(i, IMAGE_DIM) for i in images], "fake-clip"

    async def aclose(self):
        pass


class FakeImages:
    def __init__(self, broken: set[str] | None = None):
        self.broken = broken or set()

    async def fetch_b64(self, location):
        if location in self.broken:
            raise ImageFetchError(f"{location}: HTTP 404")
        return f"b64:{location}"

    async def aclose(self):
        pass


def make_pipeline(**overrides) -> Pipeline:
    deps = dict(
        music=FakeMusic(),
        movies=FakeMovies(),
        models=FakeModels(),
        images=FakeImages(),
        text_dim=TEXT_DIM,
        image_dim=IMAGE_DIM,
        text_chunk_chars=50,
    )
    deps.update(overrides)
    return Pipeline(**deps)


def run(pipeline, inp, user="u1"):
    return asyncio.run(pipeline.run(user, inp))


FULL = ProfileInput(
    text="I like long walks. I read a lot of science fiction.",
    images=["https://cdn/a.jpg", "https://cdn/b.jpg"],
    movies=["Arrival", "Parasite"],
    songs=[("Numb", "Linkin Park"), ("Nightcall", "Kavinsky")],
)


def test_full_profile_produces_concatenated_vector():
    rec = run(make_pipeline(), FULL)

    assert len(rec.embedding) == TEXT_DIM + IMAGE_DIM
    assert len(rec.text_embedding) == TEXT_DIM
    assert rec.image_embedding is not None
    assert rec.embedding == rec.text_embedding + rec.image_embedding
    assert rec.songs_resolved == 2
    assert rec.movies_resolved == 2
    assert rec.images_embedded == 2
    assert rec.failures == []


def test_all_text_is_encoded_in_a_single_round_trip():
    models = FakeModels()
    run(make_pipeline(models=models), FULL)
    assert models.text_calls == 1


def test_no_images_zero_fills_and_leaves_image_embedding_null():
    rec = run(make_pipeline(), ProfileInput(text="Just words here."))

    assert rec.image_embedding is None
    assert rec.embedding[TEXT_DIM:] == [0.0] * IMAGE_DIM
    assert rec.image_model is None


def test_profile_with_nothing_textual_is_rejected():
    with pytest.raises(EmptyProfileError):
        run(make_pipeline(), ProfileInput(images=["https://cdn/a.jpg"]))


def test_music_catalogue_outage_degrades_to_raw_titles():
    """Songs without genres still carry signal; dropped songs carry none."""
    rec = run(make_pipeline(music=FakeMusic(fail=True)), FULL)

    assert rec.songs_resolved == 0
    assert rec.song_count == 2
    assert any("music catalogue unavailable" in f for f in rec.failures)
    assert len(rec.embedding) == TEXT_DIM + IMAGE_DIM


def test_one_bad_image_is_isolated_rather_than_losing_all_of_them():
    inp = ProfileInput(
        text="Some text.",
        images=["https://cdn/good1.jpg", "https://cdn/BAD.jpg", "https://cdn/good2.jpg"],
    )
    rec = run(make_pipeline(models=FakeModels(reject_marker="BAD")), inp)

    assert rec.images_embedded == 2
    assert rec.image_embedding is not None
    assert any("BAD.jpg" in f for f in rec.failures)


def test_unfetchable_image_is_recorded_and_skipped():
    inp = ProfileInput(text="Some text.", images=["https://cdn/a.jpg", "https://cdn/gone.jpg"])
    rec = run(make_pipeline(images=FakeImages(broken={"https://cdn/gone.jpg"})), inp)

    assert rec.image_count == 2
    assert rec.images_embedded == 1
    assert any("gone.jpg" in f for f in rec.failures)


def test_model_service_outage_propagates_for_a_503():
    class DownModels(FakeModels):
        async def embed_text(self, texts):
            raise ModelServiceError("model_service unreachable")

    with pytest.raises(ModelServiceError):
        run(make_pipeline(models=DownModels()), FULL)


def test_long_profile_text_is_chunked_not_truncated():
    text = " ".join(f"This is sentence {i}." for i in range(30))
    rec = run(make_pipeline(), ProfileInput(text=text))
    assert rec.text_chunks > 1

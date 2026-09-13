"""Chroma store tests against an in-memory fake client. No server needed.

The fake mirrors the Chroma behaviours the store relies on: get_or_create
returns an existing collection unchanged (including its original metadata),
upsert replaces by id, and delete of a missing id is a no-op.
"""

from __future__ import annotations

import asyncio
import json

import pytest

from app.domain.profile_embedding import ProfileEmbedding
from app.storage.chroma_store import ChromaStore, EmbeddingSpaceMismatch

TEXT_DIM = 4
IMAGE_DIM = 3


class FakeCollection:
    def __init__(self, name: str, metadata: dict):
        self.name = name
        self.metadata = metadata
        self.rows: dict[str, tuple[list[float], dict]] = {}

    async def upsert(self, ids, embeddings, metadatas):
        for i, e, m in zip(ids, embeddings, metadatas):
            self.rows[i] = (list(e), dict(m))

    async def get(self, ids, include):
        found = [i for i in ids if i in self.rows]
        return {
            "ids": found,
            "embeddings": [self.rows[i][0] for i in found],
            "metadatas": [self.rows[i][1] for i in found],
        }

    async def delete(self, ids):
        for i in ids:
            self.rows.pop(i, None)


class FakeClient:
    def __init__(self):
        self.collections: dict[str, FakeCollection] = {}

    async def get_or_create_collection(self, name, metadata):
        if name not in self.collections:
            self.collections[name] = FakeCollection(name, metadata)
        return self.collections[name]


def make_store(client=None, **overrides) -> ChromaStore:
    kwargs = dict(
        prefix="profile_",
        text_dim=TEXT_DIM,
        image_dim=IMAGE_DIM,
        text_model="all-MiniLM-L6-v2",
        image_model="clip-ViT-B-32",
    )
    kwargs.update(overrides)
    return ChromaStore(client or FakeClient(), **kwargs)


def record(user_id="u1", with_image=True, failures=None) -> ProfileEmbedding:
    text = [1.0, 0.0, 0.0, 0.0]
    image = [0.0, 1.0, 0.0] if with_image else None
    return ProfileEmbedding(
        user_id=user_id,
        embedding=text + (image or [0.0, 0.0, 0.0]),
        text_embedding=text,
        image_embedding=image,
        text_model="all-MiniLM-L6-v2",
        image_model="clip-ViT-B-32" if with_image else None,
        song_count=2,
        songs_resolved=2,
        image_count=1,
        images_embedded=1 if with_image else 0,
        failures=failures or [],
    )


def run(coro):
    return asyncio.run(coro)


def test_creates_three_cosine_collections_with_provenance():
    client = FakeClient()
    run(make_store(client).ensure_schema())

    assert set(client.collections) == {"profile_combined", "profile_text", "profile_image"}
    for c in client.collections.values():
        assert c.metadata["hnsw:space"] == "cosine"
    assert client.collections["profile_text"].metadata["model"] == "all-MiniLM-L6-v2"
    assert client.collections["profile_image"].metadata["model"] == "clip-ViT-B-32"
    assert client.collections["profile_combined"].metadata["dim"] == TEXT_DIM + IMAGE_DIM


def test_prefix_names_the_collections():
    client = FakeClient()
    run(make_store(client, prefix="v2_").ensure_schema())
    assert set(client.collections) == {"v2_combined", "v2_text", "v2_image"}


def test_upsert_then_get_round_trips_vectors_and_metadata():
    async def go():
        store = make_store()
        await store.upsert(record(failures=["image not fetched: x"]))
        return await store.get("u1")

    row = run(go())
    assert row["embedding"] == [1.0, 0.0, 0.0, 0.0, 0.0, 1.0, 0.0]
    assert row["text_embedding"] == [1.0, 0.0, 0.0, 0.0]
    assert row["image_embedding"] == [0.0, 1.0, 0.0]
    assert row["has_image"] is True
    assert row["songs_resolved"] == 2
    # Stored as a JSON string because metadata must be scalar; decoded on read.
    assert row["failures"] == ["image not fetched: x"]


def test_redelivery_replaces_rather_than_duplicates():
    client = FakeClient()

    async def go():
        store = make_store(client)
        await store.upsert(record())
        await store.upsert(record())

    run(go())
    for c in client.collections.values():
        assert len(c.rows) == 1


def test_profile_without_images_is_absent_from_image_collection():
    """No zero-padded image vector: the image search must only see real photos."""
    client = FakeClient()
    run(make_store(client).upsert(record(with_image=False)))

    assert "u1" in client.collections["profile_combined"].rows
    assert "u1" in client.collections["profile_text"].rows
    assert "u1" not in client.collections["profile_image"].rows
    assert client.collections["profile_combined"].rows["u1"][1]["image_model"] == ""


def test_removing_photos_deletes_the_old_image_vector():
    """A user who deleted every photo must not keep matching on them."""
    client = FakeClient()

    async def go():
        store = make_store(client)
        await store.upsert(record(with_image=True))
        await store.upsert(record(with_image=False))

    run(go())
    assert "u1" not in client.collections["profile_image"].rows


def test_get_missing_user_returns_none():
    assert run(make_store().get("nobody")) is None


def test_delete_removes_from_every_collection():
    client = FakeClient()

    async def go():
        store = make_store(client)
        await store.upsert(record())
        await store.delete("u1")

    run(go())
    assert all("u1" not in c.rows for c in client.collections.values())


def test_collection_built_by_a_different_model_is_refused():
    """Mixing embedding spaces in one index silently corrupts every search."""
    client = FakeClient()
    run(make_store(client, text_model="old-text-model").ensure_schema())

    with pytest.raises(EmbeddingSpaceMismatch, match="old-text-model"):
        run(make_store(client, text_model="all-MiniLM-L6-v2").ensure_schema())


def test_metadata_values_are_all_chroma_scalars():
    """Chroma rejects None, lists and dicts as metadata values."""
    client = FakeClient()
    run(make_store(client).upsert(record(with_image=False, failures=["a", "b"])))

    meta = client.collections["profile_combined"].rows["u1"][1]
    assert all(isinstance(v, (str, int, float, bool)) for v in meta.values())
    assert json.loads(meta["failures"]) == ["a", "b"]

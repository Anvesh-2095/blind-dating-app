"""Chroma storage for profile embeddings.

Three collections, one id space (the user_id):

    <prefix>combined   text + image concatenated; carries the profile metadata
    <prefix>text       text half alone
    <prefix>image      image half alone — a user with no usable photos is absent

The split is what fixes the concatenation penalty rather than merely recording
it. A photo-less profile in the combined collection has zeros in its image half,
which caps its cosine against photo profiles at about 0.71. Searching the text
collection compares everyone on text alone, and the image collection holds only
real image vectors, so neither search is skewed by padding.

Upserts are keyed by user_id, so the redelivery an at-least-once queue will
eventually produce replaces the stored vectors instead of duplicating them.
"""

from __future__ import annotations

import json
import logging
import time

from ..domain.profile_embedding import ProfileEmbedding

logger = logging.getLogger(__name__)


class EmbeddingSpaceMismatch(RuntimeError):
    """A collection holds vectors from a different model than the one loaded.

    Raised at startup rather than tolerated: cosine between vectors from two
    different encoders is meaningless, and a collection mixing them would return
    confident, wrong neighbours for every query with no error anywhere.
    """


class ChromaStore:
    def __init__(
        self,
        client,
        *,
        prefix: str,
        text_dim: int,
        image_dim: int,
        text_model: str,
        image_model: str,
    ) -> None:
        self._client = client
        self._prefix = prefix
        self._text_dim = text_dim
        self._image_dim = image_dim
        self._text_model = text_model
        self._image_model = image_model
        self._combined = None
        self._text = None
        self._image = None

    @classmethod
    async def connect(
        cls,
        host: str,
        port: int,
        *,
        prefix: str,
        text_dim: int,
        image_dim: int,
        text_model: str,
        image_model: str,
    ) -> "ChromaStore":
        import chromadb

        client = await chromadb.AsyncHttpClient(host=host, port=port)
        # Fails fast with a connection error if the instance is down, instead
        # of deferring the failure to the first upsert mid-request.
        await client.heartbeat()
        logger.info("connected to chroma at %s:%s", host, port)
        return cls(
            client,
            prefix=prefix,
            text_dim=text_dim,
            image_dim=image_dim,
            text_model=text_model,
            image_model=image_model,
        )

    async def close(self) -> None:
        """The HTTP client holds no resources that need explicit release."""

    async def ensure_schema(self) -> None:
        """Get or create the three collections and verify their provenance."""
        total = self._text_dim + self._image_dim
        self._combined = await self._collection(
            "combined",
            {"text_model": self._text_model, "image_model": self._image_model, "dim": total},
        )
        self._text = await self._collection(
            "text", {"model": self._text_model, "dim": self._text_dim}
        )
        self._image = await self._collection(
            "image", {"model": self._image_model, "dim": self._image_dim}
        )

    async def _collection(self, suffix: str, identity: dict):
        name = f"{self._prefix}{suffix}"
        collection = await self._client.get_or_create_collection(
            name=name,
            # Cosine to match how the vectors are built: every half is L2
            # normalised, so cosine is the similarity the pipeline intends.
            # Chroma's default is squared L2, which ranks the same for unit
            # vectors but reports distances nobody downstream expects.
            metadata={"hnsw:space": "cosine", **identity},
        )

        existing = collection.metadata or {}
        mismatched = {
            k: (existing.get(k), v)
            for k, v in identity.items()
            if k in existing and existing[k] != v
        }
        if mismatched:
            details = ", ".join(f"{k}: stored={a!r} loaded={b!r}" for k, (a, b) in mismatched.items())
            raise EmbeddingSpaceMismatch(
                f"collection {name!r} was built with different encoders ({details}). "
                f"Re-embed into a new collection by changing CHROMA_COLLECTION_PREFIX, "
                f"or restore the original models."
            )
        return collection

    async def upsert(self, rec: ProfileEmbedding) -> None:
        if self._combined is None:
            await self.ensure_schema()

        ids = [rec.user_id]
        metadata = {
            "text_model": rec.text_model,
            # Chroma metadata values cannot be None; an empty string is the
            # "no image model involved" marker, paired with has_image below.
            "image_model": rec.image_model or "",
            "has_image": rec.image_embedding is not None,
            "song_count": rec.song_count,
            "songs_resolved": rec.songs_resolved,
            "movie_count": rec.movie_count,
            "movies_resolved": rec.movies_resolved,
            "text_chunks": rec.text_chunks,
            "image_count": rec.image_count,
            "images_embedded": rec.images_embedded,
            # Metadata values must be scalars, so the list travels as JSON.
            "failures": json.dumps(rec.failures),
            "updated_at": int(time.time()),
        }

        await self._combined.upsert(ids=ids, embeddings=[rec.embedding], metadatas=[metadata])
        await self._text.upsert(
            ids=ids,
            embeddings=[rec.text_embedding],
            metadatas=[{"updated_at": metadata["updated_at"]}],
        )

        if rec.image_embedding is not None:
            await self._image.upsert(
                ids=ids,
                embeddings=[rec.image_embedding],
                metadatas=[{"updated_at": metadata["updated_at"]}],
            )
        else:
            # A user who removed every photo must not keep matching on the ones
            # they deleted. Absent from this collection is the correct state.
            await self._image.delete(ids=ids)

        logger.info(
            "stored embedding for %s (%d-d combined, image=%s)",
            rec.user_id,
            len(rec.embedding),
            rec.image_embedding is not None,
        )

    async def get(self, user_id: str) -> dict | None:
        if self._combined is None:
            await self.ensure_schema()

        combined = await self._combined.get(ids=[user_id], include=["embeddings", "metadatas"])
        if not combined["ids"]:
            return None

        text = await self._text.get(ids=[user_id], include=["embeddings"])
        image = await self._image.get(ids=[user_id], include=["embeddings"])

        def first_vector(result) -> list[float] | None:
            embeddings = result.get("embeddings")
            if embeddings is None or len(embeddings) == 0:
                return None
            return [float(x) for x in embeddings[0]]

        metadata = dict(combined["metadatas"][0])
        metadata["failures"] = json.loads(metadata.get("failures", "[]"))
        return {
            "user_id": user_id,
            "embedding": first_vector(combined),
            "text_embedding": first_vector(text),
            "image_embedding": first_vector(image),
            **metadata,
        }

    async def delete(self, user_id: str) -> None:
        """Remove a profile from every collection. Idempotent."""
        if self._combined is None:
            await self.ensure_schema()
        for collection in (self._combined, self._text, self._image):
            await collection.delete(ids=[user_id])

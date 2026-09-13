"""Lazily-built runtime dependencies for the embedding route.

Built on first use rather than at startup. The pipeline depends on
model_service and Postgres, and an eager lifespan would take the whole process
down whenever either is briefly unavailable — including /healthz, which then
makes an orchestrator restart a service that would have recovered by itself.
Lazy initialisation keeps the process up, reports 503 while dependencies are
missing, and retries on the next request.
"""

from __future__ import annotations

import asyncio
import logging

from ..config import Settings
from ..embeddings.images import ImageFetcher
from ..embeddings.model_client import ModelClient
from ..embeddings.pipeline import Pipeline
from ..providers.factory import build_catalog, build_movie_catalog
from ..storage.chroma_store import ChromaStore

logger = logging.getLogger(__name__)


class Runtime:
    def __init__(self, settings: Settings) -> None:
        self._settings = settings
        self._lock = asyncio.Lock()
        self._pipeline: Pipeline | None = None
        self._store: ChromaStore | None = None

    async def get(self) -> tuple[Pipeline, ChromaStore]:
        if self._pipeline and self._store:
            return self._pipeline, self._store

        async with self._lock:
            # Re-check: concurrent first requests would otherwise each open a
            # connection pool and a set of HTTP clients, leaking all but one.
            if self._pipeline and self._store:
                return self._pipeline, self._store
            await self._build()
            return self._pipeline, self._store  # type: ignore[return-value]

    async def _build(self) -> None:
        s = self._settings
        models = ModelClient(s.model_service_url)

        try:
            loaded = await models.models()
            if "text" not in loaded or "image" not in loaded:
                raise RuntimeError(
                    f"model_service has {sorted(loaded)} loaded; concatenated "
                    f"embeddings need both 'text' and 'image' (ENABLED=text,image)"
                )
            # Widths come from the running models, not from config. The table's
            # column types are built from these, so a model swap that changes
            # width fails loudly here instead of mixing incompatible vectors.
            text_dim = loaded["text"]["dim"]
            image_dim = loaded["image"]["dim"]

            store = await ChromaStore.connect(
                s.chroma_host,
                s.chroma_port,
                prefix=s.chroma_collection_prefix,
                text_dim=text_dim,
                image_dim=image_dim,
                text_model=loaded["text"]["model"],
                image_model=loaded["image"]["model"],
            )
            await store.ensure_schema()
        except BaseException:
            await models.aclose()
            raise

        self._store = store
        self._pipeline = Pipeline(
            music=build_catalog(s),
            movies=build_movie_catalog(s),
            models=models,
            images=ImageFetcher(s.allowed_image_hosts, max_bytes=s.image_max_bytes),
            text_dim=text_dim,
            image_dim=image_dim,
            text_chunk_chars=s.text_chunk_chars,
        )
        logger.info(
            "embedding runtime ready: text=%d-d image=%d-d total=%d-d",
            text_dim,
            image_dim,
            text_dim + image_dim,
        )

    async def close(self) -> None:
        if self._store:
            await self._store.close()
        if self._pipeline:
            await self._pipeline.models.aclose()
            await self._pipeline.images.aclose()

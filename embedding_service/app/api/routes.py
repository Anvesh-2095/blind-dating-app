"""HTTP binding. Validates, delegates, maps results to status codes.

Holds no rules of its own. If a behaviour here needs a test that mentions HTTP,
it belongs here; anything else belongs in `domain` or `embeddings`.
"""

from __future__ import annotations

import logging

from fastapi import APIRouter, HTTPException, Request, status

from ..domain.profile_embedding import EmbeddingShapeError
from ..embeddings.model_client import ModelServiceError
from ..embeddings.pipeline import EmptyProfileError, ProfileInput
from .schemas import ProfileContent, StoredEmbeddingResponse

logger = logging.getLogger(__name__)
router = APIRouter()


@router.get("/healthz", status_code=status.HTTP_200_OK, tags=["ops"])
def healthz() -> dict[str, str]:
    """Liveness only — deliberately does not check dependencies.

    A health check that fails when Postgres is briefly unreachable causes the
    orchestrator to kill a process that would have recovered on its own.
    Dependency state belongs in readiness, which is a separate question.
    """
    return {"status": "ok"}


@router.post(
    "/v1/profiles/{user_id}/store_embeddings",
    response_model=StoredEmbeddingResponse,
    status_code=status.HTTP_200_OK,
    tags=["profiles"],
)
async def store_embeddings(
    user_id: str, content: ProfileContent, request: Request
) -> StoredEmbeddingResponse:
    """Enrich, embed and store a profile. Synchronous — expect tens of seconds.

    Called by the profile service's queue worker, not by a user. Most of the
    time is MusicBrainz at one request per second, so a caller needs a read
    timeout sized for that rather than a typical API default.

    Idempotent: the store upserts on user_id, so the redelivery an at-least-once
    queue will eventually produce replaces the row rather than duplicating it.
    """
    try:
        pipeline, store = await request.app.state.runtime.get()
    except Exception as exc:
        logger.warning("embedding runtime unavailable: %s", exc)
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail=f"embedding pipeline unavailable: {exc}",
        ) from exc

    inp = ProfileInput(
        text=content.text,
        images=content.images,
        movies=content.movies,
        songs=[(s.title, s.artist) for s in content.songs],
    )

    try:
        record = await pipeline.run(user_id, inp)
    except EmptyProfileError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(exc)
        ) from exc
    except ModelServiceError as exc:
        # Retryable from the caller's side: the input was fine, the encoder was
        # not reachable. 503 tells the queue worker to back off and redeliver.
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc)
        ) from exc
    except EmbeddingShapeError:
        logger.exception("embedding shape mismatch for %s", user_id)
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail="embedding dimensions did not match the stored schema",
        ) from None

    try:
        await store.upsert(record)
    except Exception as exc:
        logger.exception("failed to store embedding for %s", user_id)
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail="embedding computed but could not be stored",
        ) from exc

    return StoredEmbeddingResponse(
        user_id=record.user_id,
        dim=len(record.embedding),
        text_dim=len(record.text_embedding),
        image_dim=len(record.embedding) - len(record.text_embedding),
        has_image_embedding=record.image_embedding is not None,
        text_model=record.text_model,
        image_model=record.image_model,
        song_count=record.song_count,
        songs_resolved=record.songs_resolved,
        movie_count=record.movie_count,
        movies_resolved=record.movies_resolved,
        text_chunks=record.text_chunks,
        image_count=record.image_count,
        images_embedded=record.images_embedded,
        failures=record.failures,
    )

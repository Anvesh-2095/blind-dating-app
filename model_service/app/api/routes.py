"""HTTP binding for inference. Validates, delegates, maps errors to codes."""

from __future__ import annotations

import logging

from fastapi import APIRouter, HTTPException, status

from ..config import get_settings
from ..encoders.base import EncoderError
from ..encoders.registry import registry
from .schemas import EmbedRequest, EmbedResponse, ModelInfo, ModelsResponse

logger = logging.getLogger(__name__)
router = APIRouter()


@router.get("/healthz", tags=["ops"])
def healthz() -> dict[str, str]:
    """Liveness. Does not touch the models — see readyz."""
    return {"status": "ok"}


@router.get("/readyz", tags=["ops"])
def readyz() -> dict[str, object]:
    """Readiness: are the weights actually resident?

    Separate from liveness because the failure modes differ. A process whose
    models failed to load will never recover by being left alone, but it also
    should not be restarted in a loop — it should be pulled from the load
    balancer and looked at.
    """
    names = registry.names()
    if not names:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail="no encoders loaded",
        )
    return {"status": "ready", "encoders": names}


@router.get("/v1/models", response_model=ModelsResponse, tags=["models"])
def list_models() -> ModelsResponse:
    """What is loaded, and crucially what width each model emits."""
    return ModelsResponse(
        models=[
            ModelInfo(
                name=e.info.name,
                model=e.info.model,
                dim=e.info.dim,
                device=e.info.device,
                normalized=e.info.normalized,
            )
            for e in registry.all()
        ]
    )


@router.post("/v1/embed/{encoder}", response_model=EmbedResponse, tags=["embed"])
def embed(encoder: str, req: EmbedRequest) -> EmbedResponse:
    """Encode a batch with the named encoder (`text` or `image`).

    One route parameterised by encoder rather than two near-identical routes:
    the request and response shapes are identical, and the only thing that
    differs is which weights the bytes go through.
    """
    enc = registry.get(encoder)
    if enc is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"unknown encoder {encoder!r}; loaded: {registry.names()}",
        )

    max_batch = get_settings().max_batch
    if len(req.inputs) > max_batch:
        raise HTTPException(
            status_code=status.HTTP_413_REQUEST_ENTITY_TOO_LARGE,
            detail=f"batch of {len(req.inputs)} exceeds MAX_BATCH={max_batch}",
        )

    try:
        vectors = enc.encode(req.inputs)
    except EncoderError as exc:
        # The caller sent something unusable — a malformed image, bad base64.
        # Their problem to fix, so 422 rather than 500.
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)
        ) from exc
    except Exception:
        # Ours: OOM, a CUDA fault, a model bug. Log with the stack, tell the
        # caller nothing about our internals.
        logger.exception("encode failed on %s", encoder)
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail="encoding failed",
        ) from None

    return EmbedResponse(
        model=enc.info.model,
        dim=enc.info.dim,
        normalized=enc.info.normalized,
        vectors=vectors,
    )

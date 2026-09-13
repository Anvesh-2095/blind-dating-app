"""Wire shapes for the inference API."""

from __future__ import annotations

from pydantic import BaseModel, Field


class EmbedRequest(BaseModel):
    """A batch of items to encode.

    The per-request cap is enforced in the route rather than here, because the
    limit is configuration and a schema constraint would bake it into the
    OpenAPI document as if it were part of the contract.
    """

    inputs: list[str] = Field(min_length=1)


class EmbedResponse(BaseModel):
    model: str
    dim: int
    normalized: bool
    #: One vector per input, in the order given. Callers rely on positional
    #: correspondence, so a partial success is not representable by design —
    #: a batch either encodes wholly or fails.
    vectors: list[list[float]]


class ModelInfo(BaseModel):
    name: str
    model: str
    dim: int
    device: str
    normalized: bool


class ModelsResponse(BaseModel):
    """Advertises what this process actually loaded.

    Consumers pin an expected width in their own config; this is what lets them
    verify it at startup instead of discovering a mismatch through degraded
    match quality weeks later.
    """

    models: list[ModelInfo]

"""Encoders backed by sentence-transformers.

Both models live behind the same library on purpose: `all-MiniLM-L6-v2` and
`clip-ViT-B-32` are both loadable as a SentenceTransformer and both expose
`.encode()`, so text and image share one loading path, one device story and one
normalisation flag. Hand-rolling a separate `transformers` CLIP pipeline would
buy a second way to do the same thing.
"""

from __future__ import annotations

import base64
import binascii
import io
import logging

from .base import EncoderError, EncoderInfo, model_display_name

logger = logging.getLogger(__name__)


def _load(model_name: str, device: str):
    """Import and construct inside the function, not at module import.

    sentence-transformers pulls in torch, which costs seconds and hundreds of
    megabytes. Importing it at module scope would make every process that
    merely imports this package — including test collection — pay that.
    """
    from sentence_transformers import SentenceTransformer

    logger.info("loading model %s on %s", model_name, device)
    return SentenceTransformer(model_name, device=device)


class TextEncoder:
    """MiniLM over free text and tag strings."""

    def __init__(self, model_name: str, device: str, normalize: bool) -> None:
        self._model = _load(model_name, device)
        self._info = EncoderInfo(
            name="text",
            model=model_display_name(model_name),
            # Asked of the model rather than configured. A hardcoded width that
            # disagrees with the loaded model is undetectable until match
            # quality degrades.
            dim=self._model.get_embedding_dimension(),
            device=device,
            normalized=normalize,
        )
        self._normalize = normalize

    @property
    def info(self) -> EncoderInfo:
        return self._info

    def encode(self, items: list[str]) -> list[list[float]]:
        if not items:
            return []
        vectors = self._model.encode(
            items,
            normalize_embeddings=self._normalize,
            convert_to_numpy=True,
            show_progress_bar=False,
        )
        return vectors.tolist()


class ImageEncoder:
    """CLIP over images supplied as base64-encoded bytes.

    Bytes rather than URLs, deliberately. A model service that fetches remote
    URLs needs network egress, storage credentials, and an allowlist — and
    without one it is an SSRF primitive that will happily dereference anything
    a caller names, including internal addresses. Fetching belongs to the
    service that already holds storage credentials; this one stays a pure
    function of its input.

    The cost is roughly 33% payload inflation from base64. If that becomes the
    bottleneck the answer is a shared-storage handle, not URL fetching here.
    """

    def __init__(self, model_name: str, device: str, normalize: bool) -> None:
        self._model = _load(model_name, device)
        self._info = EncoderInfo(
            name="image",
            model=model_display_name(model_name),
            dim=self._model.get_embedding_dimension(),
            device=device,
            normalized=normalize,
        )
        self._normalize = normalize

    @property
    def info(self) -> EncoderInfo:
        return self._info

    def encode(self, items: list[str]) -> list[list[float]]:
        if not items:
            return []

        images = [self._decode(b64, i) for i, b64 in enumerate(items)]
        vectors = self._model.encode(
            images,
            normalize_embeddings=self._normalize,
            convert_to_numpy=True,
            show_progress_bar=False,
        )
        return vectors.tolist()

    @staticmethod
    def _decode(b64: str, index: int):
        from PIL import Image, UnidentifiedImageError

        try:
            raw = base64.b64decode(b64, validate=True)
        except (binascii.Error, ValueError) as exc:
            raise EncoderError(f"item {index}: not valid base64") from exc

        try:
            img = Image.open(io.BytesIO(raw))
            # CLIP's preprocessing expects RGB; a PNG with alpha or a greyscale
            # JPEG would otherwise arrive with the wrong channel count.
            return img.convert("RGB")
        except (UnidentifiedImageError, OSError) as exc:
            raise EncoderError(f"item {index}: not a readable image") from exc

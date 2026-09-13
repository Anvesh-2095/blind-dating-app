"""HTTP client for model_service.

The only place this service knows model_service exists. Inference stays over
there; this side only ships inputs and receives vectors.
"""

from __future__ import annotations

import asyncio
import logging

import httpx

logger = logging.getLogger(__name__)


class ModelServiceError(RuntimeError):
    """model_service could not produce vectors for a batch."""


class ModelClient:
    def __init__(
        self,
        base_url: str,
        *,
        batch_size: int = 64,
        timeout: float = 120.0,
        retries: int = 2,
        client: httpx.AsyncClient | None = None,
    ) -> None:
        self._base = base_url.rstrip("/")
        #: Kept below model_service's MAX_BATCH so a large profile is split
        #: here rather than rejected there with a 413.
        self._batch = batch_size
        self._retries = retries
        #: Long by default: image encoders on CPU run at tens of images per second, so a
        #: batch of 64 can legitimately take several seconds, and a timeout
        #: tuned for a JSON API would fail healthy requests.
        self._client = client or httpx.AsyncClient(timeout=timeout)

    async def aclose(self) -> None:
        await self._client.aclose()

    async def __aenter__(self) -> "ModelClient":
        return self

    async def __aexit__(self, *_exc) -> None:
        await self.aclose()

    async def models(self) -> dict[str, dict]:
        """What model_service has loaded, keyed by encoder name.

        Worth calling once at startup: it reports each model's true output
        width, and a mismatch with what the database column expects is far
        cheaper to catch at boot than as an INSERT failure mid-request.
        """
        resp = await self._request("GET", "/v1/models")
        return {m["name"]: m for m in resp["models"]}

    async def embed_text(self, texts: list[str]) -> tuple[list[list[float]], str]:
        return await self._embed("text", texts)

    async def embed_images(self, images_b64: list[str]) -> tuple[list[list[float]], str]:
        return await self._embed("image", images_b64)

    async def _embed(self, encoder: str, items: list[str]) -> tuple[list[list[float]], str]:
        """Encode in batches, preserving input order. Returns (vectors, model)."""
        if not items:
            return [], ""

        vectors: list[list[float]] = []
        model = ""
        for start in range(0, len(items), self._batch):
            chunk = items[start : start + self._batch]
            body = await self._request("POST", f"/v1/embed/{encoder}", json={"inputs": chunk})

            if len(body["vectors"]) != len(chunk):
                # Positional correspondence is the whole contract. A short
                # response would misalign every vector after the gap with the
                # wrong input, silently.
                raise ModelServiceError(
                    f"{encoder}: sent {len(chunk)} items, received "
                    f"{len(body['vectors'])} vectors"
                )
            vectors.extend(body["vectors"])
            model = body["model"]

        return vectors, model

    async def _request(self, method: str, path: str, **kwargs) -> dict:
        last: Exception | None = None

        for attempt in range(self._retries + 1):
            try:
                resp = await self._client.request(method, f"{self._base}{path}", **kwargs)
            except httpx.HTTPError as exc:
                last = exc
                if attempt < self._retries:
                    await asyncio.sleep(0.5 * (2**attempt))
                    continue
                raise ModelServiceError(
                    f"model_service unreachable at {self._base}{path}: "
                    f"{type(exc).__name__}"
                ) from exc

            if resp.status_code == 422:
                # The input was unusable — a corrupt image. Retrying sends the
                # same bytes and gets the same answer.
                raise ModelServiceError(f"model_service rejected input: {resp.text[:200]}")

            if resp.status_code >= 500 and attempt < self._retries:
                last = ModelServiceError(f"{resp.status_code}")
                await asyncio.sleep(0.5 * (2**attempt))
                continue

            if resp.status_code != 200:
                raise ModelServiceError(
                    f"model_service {path} returned {resp.status_code}: {resp.text[:200]}"
                )
            return resp.json()

        raise ModelServiceError(f"model_service {path} failed: {last}")

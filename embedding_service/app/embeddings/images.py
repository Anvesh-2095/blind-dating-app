"""Fetches image bytes from the locations a profile supplies.

This is a server-side fetch of URLs that originate with users, which makes it
an SSRF surface: a "photo" at http://169.254.169.254/latest/meta-data/ would
have this service read cloud credentials and hand them to the embedding
pipeline. The defence is a host allowlist, checked before any connection is
opened.

An allowlist rather than an IP blocklist, deliberately. Blocking private ranges
is defeated by DNS rebinding — the name resolves to a public address when
checked and a private one when fetched — and by the long tail of internal
addresses nobody remembers to list. Naming the hosts photos actually live on
has no such gaps.
"""

from __future__ import annotations

import base64
import logging
from urllib.parse import urlparse

import httpx

logger = logging.getLogger(__name__)

ALLOWED_SCHEMES = frozenset({"https", "http"})


class ImageFetchError(RuntimeError):
    """An image location could not be turned into bytes."""


class ImageFetcher:
    def __init__(
        self,
        allowed_hosts: set[str],
        *,
        max_bytes: int = 10 * 1024 * 1024,
        timeout: float = 20.0,
        client: httpx.AsyncClient | None = None,
    ) -> None:
        self._allowed = {h.lower() for h in allowed_hosts}
        self._max = max_bytes
        # follow_redirects=False: a redirect is a second fetch to a host the
        # allowlist never saw. An allowed host that 302s to 169.254.169.254
        # would otherwise walk straight around the check.
        self._client = client or httpx.AsyncClient(timeout=timeout, follow_redirects=False)

    async def aclose(self) -> None:
        await self._client.aclose()

    def check(self, location: str) -> None:
        """Reject a location before any network activity."""
        parsed = urlparse(location)

        if parsed.scheme not in ALLOWED_SCHEMES:
            raise ImageFetchError(
                f"unsupported scheme {parsed.scheme!r} in {location!r}; "
                f"only http(s) is fetched here. s3:// keys need a storage "
                f"client this service does not have yet."
            )

        host = (parsed.hostname or "").lower()
        if not self._allowed:
            raise ImageFetchError(
                "IMAGE_ALLOWED_HOSTS is empty, so no image may be fetched. "
                "Set it to the host(s) profile photos are served from."
            )
        if host not in self._allowed:
            raise ImageFetchError(f"host {host!r} is not in IMAGE_ALLOWED_HOSTS")

    async def fetch_b64(self, location: str) -> str:
        """Download an image and return it base64-encoded for model_service."""
        self.check(location)

        try:
            async with self._client.stream("GET", location) as resp:
                if resp.status_code != 200:
                    raise ImageFetchError(f"{location}: HTTP {resp.status_code}")

                # Streamed and counted rather than read whole: Content-Length
                # can be absent or wrong, and trusting it would let a hostile
                # or broken server push an unbounded body into memory.
                chunks: list[bytes] = []
                total = 0
                async for chunk in resp.aiter_bytes():
                    total += len(chunk)
                    if total > self._max:
                        raise ImageFetchError(
                            f"{location}: exceeds {self._max // (1024 * 1024)} MB limit"
                        )
                    chunks.append(chunk)
        except httpx.HTTPError as exc:
            raise ImageFetchError(f"{location}: {type(exc).__name__}") from exc

        return base64.b64encode(b"".join(chunks)).decode("ascii")

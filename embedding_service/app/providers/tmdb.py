"""TMDB implementation of the movie catalogue port.

Easier than the music path in three ways worth noting, because they explain
why this adapter is shorter:

* Genres, plot overview, year and rating all come back from the single search
  call. No second request per title, and no second vendor.
* No punitive rate limit. TMDB retired its 40-per-10-seconds cap, so lookups
  run concurrently — unlike MusicBrainz, where concurrency only queues.
* One free API key, issued immediately.

The one extra call is the genre dictionary: search returns `genre_ids`, not
names, so the id-to-name mapping is fetched once and cached for the process.
"""

from __future__ import annotations

import asyncio
import logging

import httpx

from ..domain.movies import MovieMetadata
from .music import CatalogError

logger = logging.getLogger(__name__)

API = "https://api.themoviedb.org/3"


class TMDBCatalog:
    def __init__(
        self,
        api_key: str,
        *,
        concurrency: int = 8,
        timeout: float = 10.0,
        retries: int = 2,
        backoff: float = 0.5,
        client: httpx.AsyncClient | None = None,
    ) -> None:
        if not api_key:
            raise CatalogError(
                "TMDB_API_KEY is required. Get one free at "
                "https://www.themoviedb.org/settings/api (v3 auth, API Key)."
            )

        self._key = api_key
        self._retries = retries
        self._backoff = backoff
        self._client = client or httpx.AsyncClient(timeout=timeout)
        #: Politeness rather than necessity — TMDB tolerates far more than
        #: this. Bounded anyway so a 100-title profile cannot open 100
        #: simultaneous sockets.
        self._gate = asyncio.Semaphore(concurrency)

        #: genre id -> name, fetched once. The mapping changes about never, and
        #: refetching it per lookup would double the request count for no gain.
        self._genres: dict[int, str] | None = None
        self._genres_lock = asyncio.Lock()

    async def aclose(self) -> None:
        await self._client.aclose()

    async def __aenter__(self) -> "TMDBCatalog":
        return self

    async def __aexit__(self, *_exc) -> None:
        await self.aclose()

    async def _get(self, path: str, params: dict) -> dict | None:
        """GET with retries on transport failure.

        A ConnectError is not an answer — it means the request never reached
        TMDB. Treating it like a miss would drop a film the user genuinely
        named, so it is retried with a short backoff and, if it still fails,
        raised so the caller can mark the entry as errored rather than absent.

        Retries apply only to transport failures and 5xx. A 404 or an empty
        result set is a real answer and retrying it just wastes time.
        """
        last_exc: Exception | None = None

        for attempt in range(self._retries + 1):
            try:
                resp = await self._client.get(
                    f"{API}{path}", params={**params, "api_key": self._key}
                )
                break
            except httpx.HTTPError as exc:
                last_exc = exc
                if attempt < self._retries:
                    delay = self._backoff * (2**attempt)
                    logger.warning(
                        "tmdb %s transport error (%s), retrying in %.1fs",
                        path,
                        type(exc).__name__,
                        delay,
                    )
                    await asyncio.sleep(delay)
        else:
            raise CatalogError(
                f"tmdb {path} unreachable after {self._retries + 1} attempts: "
                f"{type(last_exc).__name__}"
            )

        if resp.status_code == 401:
            # Distinct from a miss: every subsequent call will fail the same
            # way, so this is worth raising rather than degrading quietly.
            raise CatalogError(
                "TMDB rejected the API key (401). Check TMDB_API_KEY."
            )
        if resp.status_code == 429:
            retry = float(resp.headers.get("Retry-After", "1"))
            logger.warning("tmdb rate limited, waiting %.1fs", retry)
            await asyncio.sleep(retry)
            return await self._get(path, params)
        if resp.status_code != 200:
            logger.warning("tmdb %s returned %s", path, resp.status_code)
            return None

        return resp.json()

    async def _genre_map(self) -> dict[int, str]:
        if self._genres is not None:
            return self._genres

        async with self._genres_lock:
            if self._genres is not None:
                return self._genres  # another coroutine won the race

            body = await self._get("/genre/movie/list", {"language": "en-US"})
            self._genres = (
                {g["id"]: g["name"] for g in body.get("genres", [])} if body else {}
            )
            return self._genres

    async def lookup(self, titles: list[str]) -> list[MovieMetadata]:
        if not titles:
            return []

        # Fetched before the searches so every result can resolve its ids
        # without each one racing to populate the same cache.
        genres = await self._genre_map()

        # return_exceptions: one unreachable title must not discard the
        # results for every other title in the batch.
        hits = await asyncio.gather(
            *(self._search_one(t) for t in titles), return_exceptions=True
        )

        results = []
        for title, hit in zip(titles, hits):
            if isinstance(hit, BaseException):
                logger.warning("tmdb lookup failed for %r: %s", title, hit)
                results.append(
                    MovieMetadata(query_title=title, matched=False, error=str(hit))
                )
                continue
            if hit is None:
                results.append(MovieMetadata(query_title=title, matched=False))
                continue

            results.append(
                MovieMetadata(
                    query_title=title,
                    matched=True,
                    movie_id=hit["id"],
                    title=hit["title"],
                    release_year=hit["year"],
                    genres=tuple(
                        genres[g] for g in hit["genre_ids"] if g in genres
                    ),
                    overview=hit["overview"] or None,
                    vote_average=hit["vote_average"],
                    vote_count=hit["vote_count"],
                )
            )
        return results

    async def _search_one(self, title: str) -> dict | None:
        # CatalogError propagates: the caller turns it into an errored entry,
        # which is how a failed lookup stays distinguishable from a real miss.
        async with self._gate:
            body = await self._get(
                "/search/movie", {"query": title, "include_adult": "false"}
            )

        if not body:
            return None

        results = body.get("results") or []
        if not results:
            return None

        # TMDB orders by its own relevance, which weighs popularity heavily —
        # so the first result for an ambiguous title is the famous one. That is
        # usually what a user meant, and is the reason no similarity guard is
        # applied here the way MusicBrainz needed one.
        top = results[0]
        release = top.get("release_date") or ""

        return {
            "id": top.get("id"),
            "title": top.get("title"),
            "year": int(release[:4]) if release[:4].isdigit() else None,
            "genre_ids": top.get("genre_ids") or [],
            "overview": top.get("overview"),
            "vote_average": top.get("vote_average"),
            "vote_count": top.get("vote_count"),
        }

"""Spotify implementation of the music catalogue port.

Two-phase by necessity: Spotify has no genre on a track, only on an artist, so
resolving genres means searching each track and then batch-fetching the artists
those tracks belong to.
"""

from __future__ import annotations

import asyncio
import base64
import logging
import time

import httpx

from ..domain.music import TrackMetadata
from .music import CatalogError

logger = logging.getLogger(__name__)

TOKEN_URL = "https://accounts.spotify.com/api/token"
API = "https://api.spotify.com/v1"

# Spotify's documented batch ceilings. Exceeding either is a 400, so chunking
# is not an optimisation here — it is required for correctness.
ARTISTS_PER_CALL = 50
FEATURES_PER_CALL = 100

#: Refresh this far before actual expiry, so a token cannot lapse mid-flight
#: on a request that was issued while it was still technically valid.
TOKEN_SKEW_SECONDS = 60


class SpotifyCatalog:
    """Resolves tracks to genres and, where permitted, tempo.

    Construct once and reuse: the instance holds a pooled HTTP client and a
    cached access token, both of which are wasted if it is rebuilt per request.
    """

    def __init__(
        self,
        client_id: str,
        client_secret: str,
        *,
        concurrency: int = 8,
        timeout: float = 10.0,
        fetch_tempo: bool = True,
        client: httpx.AsyncClient | None = None,
    ) -> None:
        if not client_id or not client_secret:
            raise CatalogError("Spotify client_id and client_secret are required")

        self._id = client_id
        self._secret = client_secret
        self._fetch_tempo = fetch_tempo
        #: Disabled on the first refusal, like tempo. Apps created after
        #: 2024-11-27 do not receive `genres` on artist objects at all — the
        #: batch endpoint 403s and the single-artist endpoint returns the
        #: object with the field absent. Retrying per batch buys nothing.
        self._fetch_genres = True

        self._client = client or httpx.AsyncClient(timeout=timeout)
        #: Bounds in-flight searches. Spotify rate-limits per app, and firing
        #: one request per track unthrottled is the fastest way to earn a 429
        #: for every user being processed, not just this one.
        self._gate = asyncio.Semaphore(concurrency)

        self._token: str | None = None
        self._token_expiry: float = 0.0
        #: Without this, N concurrent searches that all see an expired token
        #: would each fetch a new one — a thundering herd against the auth
        #: endpoint at exactly the moment it is least welcome.
        self._token_lock = asyncio.Lock()

    async def aclose(self) -> None:
        await self._client.aclose()

    async def __aenter__(self) -> "SpotifyCatalog":
        return self

    async def __aexit__(self, *_exc) -> None:
        await self.aclose()

    # --- auth ---

    async def _access_token(self) -> str:
        if self._token and time.monotonic() < self._token_expiry:
            return self._token

        async with self._token_lock:
            # Re-check: another coroutine may have refreshed while we waited.
            if self._token and time.monotonic() < self._token_expiry:
                return self._token

            basic = base64.b64encode(f"{self._id}:{self._secret}".encode()).decode()
            try:
                resp = await self._client.post(
                    TOKEN_URL,
                    data={"grant_type": "client_credentials"},
                    headers={"Authorization": f"Basic {basic}"},
                )
            except httpx.HTTPError as exc:
                raise CatalogError(f"spotify token request failed: {exc}") from exc

            if resp.status_code != 200:
                raise CatalogError(
                    f"spotify token rejected ({resp.status_code}); "
                    f"check SPOTIFY_CLIENT_ID / SPOTIFY_CLIENT_SECRET"
                )

            body = resp.json()
            self._token = body["access_token"]
            self._token_expiry = (
                time.monotonic() + body.get("expires_in", 3600) - TOKEN_SKEW_SECONDS
            )
            return self._token

    async def _get(self, path: str, params: dict) -> httpx.Response | None:
        """GET with one 429-aware retry. Returns None on a tolerable failure."""
        for attempt in (1, 2):
            token = await self._access_token()
            try:
                resp = await self._client.get(
                    f"{API}{path}",
                    params=params,
                    headers={"Authorization": f"Bearer {token}"},
                )
            except httpx.HTTPError as exc:
                logger.warning("spotify %s failed: %s", path, exc)
                return None

            if resp.status_code == 200:
                return resp

            if resp.status_code == 429 and attempt == 1:
                # Retry-After is in seconds and is authoritative — guessing a
                # backoff instead is how an app gets its rate limit tightened.
                delay = float(resp.headers.get("Retry-After", "1"))
                logger.warning("spotify rate limited on %s, waiting %.1fs", path, delay)
                await asyncio.sleep(delay)
                continue

            if resp.status_code == 401 and attempt == 1:
                self._token = None  # force a refresh, then retry once
                continue

            logger.warning("spotify %s returned %s", path, resp.status_code)
            return resp  # returned, not swallowed: callers inspect 403

        return None

    # --- lookup ---

    async def lookup(self, tracks: list[tuple[str, str]]) -> list[TrackMetadata]:
        if not tracks:
            return []

        found = await asyncio.gather(
            *(self._search_one(title, artist) for title, artist in tracks)
        )

        artist_ids = {f["artist_id"] for f in found if f and f["artist_id"]}
        genres = await self._artist_genres(sorted(artist_ids))

        track_ids = [f["track_id"] for f in found if f]
        tempos = await self._tempos(track_ids) if self._fetch_tempo else {}

        results: list[TrackMetadata] = []
        for (title, artist), hit in zip(tracks, found):
            if hit is None:
                results.append(
                    TrackMetadata(query_title=title, query_artist=artist, matched=False)
                )
                continue

            results.append(
                TrackMetadata(
                    query_title=title,
                    query_artist=artist,
                    matched=True,
                    track_id=hit["track_id"],
                    title=hit["title"],
                    artist=hit["artist"],
                    artist_id=hit["artist_id"],
                    genres=tuple(genres.get(hit["artist_id"], ())),
                    popularity=hit["popularity"],
                    release_year=hit["release_year"],
                    tempo=tempos.get(hit["track_id"]),
                )
            )
        return results

    async def _search_one(self, title: str, artist: str) -> dict | None:
        # Field filters rather than a bare string: "Yesterday Beatles" as free
        # text matches covers, karaoke versions and tribute albums well before
        # the original.
        query = f'track:"{title}" artist:"{artist}"'

        async with self._gate:
            resp = await self._get(
                "/search", {"q": query, "type": "track", "limit": 1}
            )

        if resp is None or resp.status_code != 200:
            return None

        items = resp.json().get("tracks", {}).get("items", [])
        if not items:
            return None

        item = items[0]
        artists = item.get("artists") or [{}]
        release = (item.get("album") or {}).get("release_date") or ""

        return {
            "track_id": item["id"],
            "title": item.get("name"),
            "artist": artists[0].get("name"),
            "artist_id": artists[0].get("id"),
            "popularity": item.get("popularity"),
            # release_date may be "1997", "1997-06" or "1997-06-16" depending
            # on the precision Spotify holds; the year is the only part that is
            # always present.
            "release_year": int(release[:4]) if release[:4].isdigit() else None,
        }

    async def _artist_genres(self, artist_ids: list[str]) -> dict[str, list[str]]:
        """Artist genres, where the app is still served them.

        Verified 2026-09-13 against a newly created app: the batch endpoint
        returns 403, and `/v1/artists/{id}` returns 200 with `genres` absent
        from the object. Spotify removed the field for apps registered after
        2024-11-27 rather than merely gating it, so there is no alternative
        endpoint and no scope that restores it.

        A caller on such an app gets empty genre tuples. That is the source
        being unable to answer, not an error — but it does mean the music
        vector has to be built from something other than a genre taxonomy.
        """
        genres: dict[str, list[str]] = {}
        if not self._fetch_genres:
            return genres

        for i in range(0, len(artist_ids), ARTISTS_PER_CALL):
            chunk = artist_ids[i : i + ARTISTS_PER_CALL]
            resp = await self._get("/artists", {"ids": ",".join(chunk)})

            if resp is not None and resp.status_code == 403:
                logger.warning(
                    "spotify /artists returned 403 - this app cannot read artist "
                    "genres (removed for apps created after 2024-11-27). Genre "
                    "tags will be empty for every track."
                )
                self._fetch_genres = False
                return genres

            if resp is None or resp.status_code != 200:
                continue

            for a in resp.json().get("artists", []):
                if a:
                    genres[a["id"]] = a.get("genres", [])

        return genres

    async def _tempos(self, track_ids: list[str]) -> dict[str, float]:
        """Audio features, where the app is still permitted to read them.

        Spotify restricted /audio-features in late November 2024: apps created
        after that date receive 403 regardless of scope. There is no workaround
        through this provider, so a 403 disables tempo for the process rather
        than being retried per batch — and the caller sees `tempo=None`, which
        `TrackMetadata` documents as normal.

        This is worth knowing because the profile design's "average BPM" plan
        assumes this endpoint. If the app is new, that signal needs a different
        source or needs dropping.
        """
        tempos: dict[str, float] = {}

        for i in range(0, len(track_ids), FEATURES_PER_CALL):
            chunk = track_ids[i : i + FEATURES_PER_CALL]
            resp = await self._get("/audio-features", {"ids": ",".join(chunk)})

            if resp is not None and resp.status_code == 403:
                # ASCII only: this lands on consoles whose encoding is not
                # UTF-8, where a non-ASCII character is mangled or raises.
                logger.warning(
                    "spotify /audio-features returned 403 - this app cannot read "
                    "audio features (restricted for apps created after 2024-11-27). "
                    "Tempo will be unavailable; disable fetch_tempo to skip the call."
                )
                self._fetch_tempo = False
                return tempos

            if resp is None or resp.status_code != 200:
                continue

            for f in resp.json().get("audio_features", []):
                if f and f.get("tempo"):
                    tempos[f["id"]] = float(f["tempo"])

        return tempos

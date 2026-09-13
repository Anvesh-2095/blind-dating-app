"""MusicBrainz implementation of the music catalogue port.

Chosen characteristics, and what they cost:

* No API key, open data. Nothing to provision, nothing to rotate.
* One request per second, enforced server-side. This is the dominant design
  constraint — see `_RateLimiter`. Lookups are therefore batch work, never
  something to do inside a request a user is waiting on.
* No tempo. MusicBrainz holds no BPM for recordings, so `tempo` is always
  None here. That is a property of the source, not a failure.
* Fuzzy search that almost always returns *something*, which is why the
  relevance score is checked rather than trusted — see MIN_SCORE.
"""

from __future__ import annotations

import asyncio
import logging
import time

import httpx

from ..domain.music import TrackMetadata
from .music import CatalogError

logger = logging.getLogger(__name__)

API = "https://musicbrainz.org/ws/2"

#: MusicBrainz asks for one request per second from anonymous clients and
#: blocks clients that ignore it. Exceeding this does not degrade gracefully.
MIN_INTERVAL_SECONDS = 1.0

#: Search relevance, 0-100. MusicBrainz returns a best effort for nearly any
#: query, so a typo yields a confident-looking wrong answer rather than a miss.
#: Below this, treat the result as no match — a wrong artist's genres are worse
#: than no genres, because they enter the vector as though they were real.
MIN_SCORE = 80


class _RateLimiter:
    """Serialises requests to at most one per `min_interval`.

    A lock rather than a semaphore because the constraint is spacing, not
    concurrency: two requests 10 ms apart violate it even though only one was
    ever in flight. Holding the lock across the sleep is what enforces that.
    """

    def __init__(self, min_interval: float) -> None:
        self._min = min_interval
        self._lock = asyncio.Lock()
        self._last = 0.0

    async def acquire(self) -> None:
        async with self._lock:
            wait = self._min - (time.monotonic() - self._last)
            if wait > 0:
                await asyncio.sleep(wait)
            self._last = time.monotonic()


class MusicBrainzCatalog:
    """Resolves tracks to genres via MusicBrainz.

    Two phases, like the Spotify adapter, and for the same reason: genres hang
    off the artist, not the recording. Unlike Spotify there is no batch artist
    endpoint, so each distinct artist costs its own request — which is why
    artists are de-duplicated before lookup. A user's ten tracks by three
    artists cost 13 requests, not 20.
    """

    def __init__(
        self,
        user_agent: str,
        *,
        timeout: float = 15.0,
        min_interval: float = MIN_INTERVAL_SECONDS,
        min_score: int = MIN_SCORE,
        client: httpx.AsyncClient | None = None,
    ) -> None:
        if not user_agent or "(" not in user_agent:
            raise CatalogError(
                "MusicBrainz requires a User-Agent identifying the application "
                "and a contact, e.g. "
                "'BlindDate/0.1 ( ops@example.com )'. Requests without one are "
                "blocked, and a generic one gets the whole app rate-limited."
            )

        self._ua = user_agent
        self._min_score = min_score
        self._limiter = _RateLimiter(min_interval)
        self._client = client or httpx.AsyncClient(
            timeout=timeout, headers={"User-Agent": user_agent}
        )

    async def aclose(self) -> None:
        await self._client.aclose()

    async def __aenter__(self) -> "MusicBrainzCatalog":
        return self

    async def __aexit__(self, *_exc) -> None:
        await self.aclose()

    async def _get(self, path: str, params: dict) -> dict | None:
        await self._limiter.acquire()

        params = {**params, "fmt": "json"}
        try:
            resp = await self._client.get(f"{API}{path}", params=params)
        except httpx.HTTPError as exc:
            logger.warning("musicbrainz %s failed: %s", path, exc)
            return None

        if resp.status_code == 503:
            # MusicBrainz signals "you are going too fast" with 503 rather than
            # 429. One retry after a full interval; beyond that, back off and
            # let the caller see a miss rather than hammering a service that is
            # already asking us to stop.
            logger.warning("musicbrainz throttled on %s, backing off", path)
            await asyncio.sleep(MIN_INTERVAL_SECONDS)
            await self._limiter.acquire()
            try:
                resp = await self._client.get(f"{API}{path}", params=params)
            except httpx.HTTPError as exc:
                logger.warning("musicbrainz retry failed: %s", exc)
                return None

        if resp.status_code != 200:
            logger.warning("musicbrainz %s returned %s", path, resp.status_code)
            return None

        return resp.json()

    async def lookup(self, tracks: list[tuple[str, str]]) -> list[TrackMetadata]:
        if not tracks:
            return []

        # Serial, not gathered. Concurrency here would only queue behind the
        # rate limiter while making the traffic pattern look like an attack.
        hits: list[dict | None] = []
        for title, artist in tracks:
            hits.append(await self._search_one(title, artist))

        artist_ids = {h["artist_id"] for h in hits if h and h["artist_id"]}
        genres = {}
        for mbid in sorted(artist_ids):
            genres[mbid] = await self._artist_genres(mbid)

        results: list[TrackMetadata] = []
        for (title, artist), hit in zip(tracks, hits):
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
                    track_id=hit["mbid"],
                    title=hit["title"],
                    artist=hit["artist"],
                    artist_id=hit["artist_id"],
                    genres=tuple(genres.get(hit["artist_id"], ())),
                    # MusicBrainz has no popularity metric and no BPM. Left
                    # None rather than substituted: a fabricated default would
                    # be indistinguishable from a real value downstream.
                    popularity=None,
                    release_year=hit["release_year"],
                    tempo=None,
                )
            )
        return results

    async def _search_one(self, title: str, artist: str) -> dict | None:
        query = f'recording:"{title}" AND artist:"{artist}"'
        body = await self._get("/recording", {"query": query, "limit": 1})
        if not body:
            return None

        recordings = body.get("recordings") or []
        if not recordings:
            return None

        rec = recordings[0]
        if rec.get("score", 0) < self._min_score:
            logger.debug(
                "musicbrainz low-confidence match for %r by %r (score %s)",
                title,
                artist,
                rec.get("score"),
            )
            return None

        credits = rec.get("artist-credit") or [{}]
        artist_obj = credits[0].get("artist") or {}

        # A recording appears on many releases; the earliest date is the
        # closest thing to "when this came out". Reissues would otherwise make
        # a 1970s track look contemporary.
        dates = [
            r.get("date", "")
            for r in (rec.get("releases") or [])
            if r.get("date")
        ]
        year = min((d[:4] for d in dates if d[:4].isdigit()), default=None)

        return {
            "mbid": rec.get("id"),
            "title": rec.get("title"),
            "artist": artist_obj.get("name"),
            "artist_id": artist_obj.get("id"),
            "release_year": int(year) if year else None,
        }

    async def genres_for_artist(self, name: str) -> list[str]:
        """Resolve an artist by name and return their genres.

        The join used when another source supplies identity: Spotify gives an
        artist *name*, MusicBrainz needs its own MBID, so the name is the only
        available key. Costs two requests — a search and a lookup — and at one
        request per second that is two seconds per distinct artist.

        Guarded twice, because a fuzzy match here is worse than no match: a
        wrong artist's genres enter the taste vector indistinguishable from
        real ones. The search score must clear MIN_SCORE *and* the returned
        name must equal the query case-insensitively.

        A more exact join exists — MusicBrainz stores Spotify URLs as artist
        relationships, so `/url?resource=open.spotify.com/artist/{id}` returns
        the MBID with no ambiguity at all. It is not used here because coverage
        is partial, and a name that resolves is better than an exact join that
        is frequently absent. Worth revisiting if wrong-artist matches show up
        in the data.
        """
        body = await self._get("/artist", {"query": f'artist:"{name}"', "limit": 1})
        if not body:
            return []

        artists = body.get("artists") or []
        if not artists:
            return []

        top = artists[0]
        if top.get("score", 0) < self._min_score:
            logger.debug("musicbrainz low-confidence artist %r (score %s)",
                         name, top.get("score"))
            return []

        if (top.get("name") or "").casefold() != name.casefold():
            logger.debug("musicbrainz resolved %r to %r; rejecting as ambiguous",
                         name, top.get("name"))
            return []

        return await self._artist_genres(top["id"])

    async def _artist_genres(self, mbid: str) -> list[str]:
        """Curated genres, falling back to folksonomy tags.

        MusicBrainz distinguishes the two: `genres` is a moderated vocabulary,
        `tags` is whatever users typed. Genres are cleaner but sparser, so tags
        are the fallback rather than being merged in — mixing them would put
        "seen live" and "favourites" into a taste vector.
        """
        body = await self._get(f"/artist/{mbid}", {"inc": "genres+tags"})
        if not body:
            return []

        genres = body.get("genres") or []
        if genres:
            # Counts are votes; ordering by them puts the consensus genre first
            # for any consumer that truncates the list.
            return [
                g["name"]
                for g in sorted(genres, key=lambda g: -g.get("count", 0))
                if g.get("name")
            ]

        tags = body.get("tags") or []
        return [
            t["name"]
            for t in sorted(tags, key=lambda t: -t.get("count", 0))
            if t.get("name") and t.get("count", 0) > 0
        ][:5]

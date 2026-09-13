"""Spotify for identity, MusicBrainz for genres.

Neither source is sufficient alone, and their weaknesses are complementary:

* Spotify has the better search and returns canonical titles, release years and
  popularity, in batched requests with no meaningful rate limit. It no longer
  serves genres to apps created after 2024-11-27 — the field is absent from
  artist objects, not merely gated.
* MusicBrainz has genres, including good coverage of non-Western music, and
  needs no credentials. It is limited to one request per second and its search
  is fuzzy enough to need guarding.

Composing them costs one MusicBrainz round trip per *distinct artist* rather
than per track, which is what makes the rate limit survivable: a twenty-track
profile by eight artists pays eight lookups, not twenty.
"""

from __future__ import annotations

import logging

from ..domain.music import TrackMetadata
from .musicbrainz import MusicBrainzCatalog
from .spotify import SpotifyCatalog

logger = logging.getLogger(__name__)


class CompositeCatalog:
    """A MusicCatalog assembled from two others.

    Implements the same port it consumes, so nothing downstream can tell it
    apart from a single-source catalogue — which is the point: the split is an
    artefact of what two vendors happen to serve today, not something the
    domain should know about.
    """

    def __init__(
        self,
        spotify: SpotifyCatalog,
        musicbrainz: MusicBrainzCatalog,
    ) -> None:
        self._spotify = spotify
        self._musicbrainz = musicbrainz
        #: Artist name (casefolded) -> genres, for this process.
        #:
        #: Popular artists recur constantly across users, and each miss costs
        #: two seconds of rate-limited round trips. This is deliberately only a
        #: process-local cache: a shared cache belongs in Redis with a TTL, and
        #: pretending otherwise here would produce a cache that silently
        #: diverges between instances.
        self._genre_cache: dict[str, list[str]] = {}

    async def aclose(self) -> None:
        await self._spotify.aclose()
        await self._musicbrainz.aclose()

    async def __aenter__(self) -> "CompositeCatalog":
        return self

    async def __aexit__(self, *_exc) -> None:
        await self.aclose()

    async def lookup(self, tracks: list[tuple[str, str]]) -> list[TrackMetadata]:
        resolved = await self._spotify.lookup(tracks)

        # Spotify's canonical artist name, not the user's spelling: it is the
        # better query for MusicBrainz, and de-duplicating on the user's
        # version would miss "radiohead" and "Radiohead" as the same artist.
        names = {
            r.artist
            for r in resolved
            if r.matched and r.artist and not r.genres
        }

        genres_by_name = await self._genres_for(names)

        return [
            self._with_genres(r, genres_by_name) if r.matched else r
            for r in resolved
        ]

    async def _genres_for(self, names: set[str]) -> dict[str, list[str]]:
        out: dict[str, list[str]] = {}

        # Serial by necessity — the MusicBrainz limiter would serialise these
        # anyway, and issuing them concurrently only makes the traffic pattern
        # look worse for no gain.
        for name in sorted(names):
            key = name.casefold()
            if key in self._genre_cache:
                out[key] = self._genre_cache[key]
                continue

            try:
                genres = await self._musicbrainz.genres_for_artist(name)
            except Exception:
                # Genre enrichment is additive. Losing it degrades the music
                # vector; failing the whole lookup would lose the identity data
                # Spotify already returned successfully.
                logger.exception("musicbrainz genre lookup failed for %r", name)
                genres = []

            self._genre_cache[key] = genres
            out[key] = genres

        return out

    @staticmethod
    def _with_genres(
        track: TrackMetadata, genres_by_name: dict[str, list[str]]
    ) -> TrackMetadata:
        if track.genres or not track.artist:
            return track

        genres = genres_by_name.get(track.artist.casefold(), [])
        if not genres:
            return track

        # TrackMetadata is frozen, so this is a replacement rather than a
        # mutation — which also keeps the un-enriched version valid if a caller
        # held a reference to it.
        return TrackMetadata(
            query_title=track.query_title,
            query_artist=track.query_artist,
            matched=track.matched,
            track_id=track.track_id,
            title=track.title,
            artist=track.artist,
            artist_id=track.artist_id,
            genres=tuple(genres),
            popularity=track.popularity,
            release_year=track.release_year,
            tempo=track.tempo,
        )

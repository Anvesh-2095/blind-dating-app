"""Construction and one-call helpers for music metadata.

The only module that names a concrete adapter. Everything else holds a
`MusicCatalog`, so switching providers is a config change rather than an edit.
"""

from __future__ import annotations

from ..config import Settings, get_settings
from ..domain.movies import MovieMetadata
from ..domain.music import TrackMetadata
from .composite import CompositeCatalog
from .movies import MovieCatalog
from .music import MusicCatalog
from .musicbrainz import MusicBrainzCatalog
from .spotify import SpotifyCatalog
from .tmdb import TMDBCatalog


def build_catalog(settings: Settings | None = None) -> MusicCatalog:
    """Build the catalogue named by MUSIC_PROVIDER.

    Use this when you will make more than one lookup: the returned object holds
    a pooled HTTP client, a cached Spotify token and the composite's artist
    genre cache, all of which are thrown away when it closes.

        async with build_catalog() as cat:
            for user in users:
                await cat.lookup(user.tracks)
    """
    settings = settings or get_settings()
    settings.require_music_credentials()

    if settings.music_provider == "spotify":
        return SpotifyCatalog(
            settings.spotify_client_id, settings.spotify_client_secret
        )
    if settings.music_provider == "musicbrainz":
        return MusicBrainzCatalog(settings.musicbrainz_user_agent)

    return CompositeCatalog(
        SpotifyCatalog(settings.spotify_client_id, settings.spotify_client_secret),
        MusicBrainzCatalog(settings.musicbrainz_user_agent),
    )


async def get_metadata(
    tracks: list[tuple[str, str]],
    *,
    settings: Settings | None = None,
) -> list[TrackMetadata]:
    """Look up several tracks in one call, handling construction and teardown.

        from app.providers.factory import get_metadata

        results = await get_metadata([
            ("Weird Fishes", "Radiohead"),
            ("Nightcall", "Kavinsky"),
        ])

    One result per input, in order, misses included.

    Convenience, not the efficient path: each call authenticates with Spotify
    afresh and discards the artist genre cache, so enriching two users costs
    two token requests and re-looks-up any artist they share. Hold a catalog
    from `build_catalog` for anything in a loop.
    """
    if not tracks:
        return []

    async with build_catalog(settings) as cat:  # type: ignore[attr-defined]
        return await cat.lookup(tracks)


async def get_one(
    title: str,
    artist: str,
    *,
    settings: Settings | None = None,
) -> TrackMetadata:
    """Look up a single track.

        meta = await get_one("Nightcall", "Kavinsky")
        print(meta.genres, meta.release_year)

    Always returns a result — check `.matched` rather than expecting None, so
    a miss carries the query that produced it.
    """
    [result] = await get_metadata([(title, artist)], settings=settings)
    return result


def build_movie_catalog(settings: Settings | None = None) -> MovieCatalog:
    """Build the film catalogue. Only TMDB today, behind the port regardless."""
    settings = settings or get_settings()
    return TMDBCatalog(settings.tmdb_api_key)


async def get_movies(
    titles: list[str],
    *,
    settings: Settings | None = None,
) -> list[MovieMetadata]:
    """Look up several films in one call.

        results = await get_movies(["Arrival", "In the Mood for Love"])

    One result per input, in order, misses included. Unlike the music path this
    is genuinely concurrent — TMDB has no meaningful rate limit — so a long
    list costs little more than a short one.
    """
    if not titles:
        return []

    async with build_movie_catalog(settings) as cat:  # type: ignore[attr-defined]
        return await cat.lookup(titles)


async def get_movie(
    title: str,
    *,
    settings: Settings | None = None,
) -> MovieMetadata:
    """Look up a single film. Check `.matched` rather than expecting None."""
    [result] = await get_movies([title], settings=settings)
    return result

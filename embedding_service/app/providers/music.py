"""The music catalogue port.

A Protocol so the rest of the service depends on the capability, not on
Spotify. Genre coverage, licensing and rate limits all differ between
providers, and the one thing you can be confident of is that this choice will
be revisited.
"""

from __future__ import annotations

from typing import Protocol

from ..domain.music import TrackMetadata


class MusicCatalog(Protocol):
    async def lookup(
        self, tracks: list[tuple[str, str]]
    ) -> list[TrackMetadata]:
        """Resolve (title, artist) pairs to metadata.

        Returns one result per input, in the same order, including misses.
        Positional correspondence is part of the contract — callers pair
        results back to the user's original list by index.
        """
        ...


class CatalogError(RuntimeError):
    """The provider could not be reached or refused the credentials.

    Distinct from a track simply not being found, which is a normal result
    carried by `TrackMetadata.matched`, not an exception.
    """

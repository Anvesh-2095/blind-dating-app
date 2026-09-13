"""The movie catalogue port.

Separate from `MusicCatalog` rather than a generic "catalogue" abstraction over
both: the two return different data, are keyed differently (a film by title, a
track by title *and* artist), and will diverge further as each gains
vendor-specific fields. A shared supertype would be an interface satisfied by
neither.
"""

from __future__ import annotations

from typing import Protocol

from ..domain.movies import MovieMetadata


class MovieCatalog(Protocol):
    async def lookup(self, titles: list[str]) -> list[MovieMetadata]:
        """Resolve film titles to metadata.

        One result per input, in the same order, misses included. Callers pair
        results back to the user's list by index.
        """
        ...

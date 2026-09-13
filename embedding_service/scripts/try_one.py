"""Smallest possible exercise of get_one().

    python scripts/try_one.py
    python scripts/try_one.py "Bohemian Rhapsody" "Queen"
"""

from __future__ import annotations

import asyncio
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from app.providers.factory import get_one  # noqa: E402


async def main() -> None:
    title = sys.argv[1] if len(sys.argv) > 1 else "I Want It That Way"
    artist = sys.argv[2] if len(sys.argv) > 2 else "Backstreet Boys"

    print(f"looking up: {title} - {artist}\n")
    meta = await get_one(title, artist)

    if not meta.matched:
        print(f"no match for {meta.query_title!r} by {meta.query_artist!r}")
        return

    print(f"  title      {meta.title}")
    print(f"  artist     {meta.artist}")
    print(f"  year       {meta.release_year}")
    print(f"  genres     {', '.join(meta.genres) or '(none)'}")
    print(f"  popularity {meta.popularity}")
    print(f"  tempo      {meta.tempo}")


if __name__ == "__main__":
    asyncio.run(main())

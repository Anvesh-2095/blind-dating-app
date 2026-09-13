"""Live check against a real music catalogue.

    python scripts/check_music.py
    python scripts/check_music.py "Weird Fishes:Radiohead" "Nightcall:Kavinsky"

Reads .env (see .env.example). MUSIC_PROVIDER selects spotify or musicbrainz.

Beyond confirming lookups work, this answers two questions the profile design
depends on: how much of your users' music actually carries genre tags, and
whether an average-BPM signal is available at all.
"""

from __future__ import annotations

import asyncio
import logging
import os
import sys

# Run from anywhere without installing the package.
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, ROOT)

from app.config import Settings  # noqa: E402
from app.domain.music import genre_distribution  # noqa: E402
from app.providers.factory import build_catalog  # noqa: E402
from app.providers.music import CatalogError  # noqa: E402

DEFAULT_TRACKS = [
    ("Weird Fishes", "Radiohead"),
    ("Nightcall", "Kavinsky"),
    ("Kabira", "Arijit Singh"),
    ("Bohemian Rhapsody", "Queen"),
    ("Definitely Not A Real Song", "Nobody At All"),
]


def parse_args(argv: list[str]) -> list[tuple[str, str]]:
    if not argv:
        return DEFAULT_TRACKS

    tracks = []
    for arg in argv:
        if ":" not in arg:
            sys.exit(f"expected 'Title:Artist', got {arg!r}")
        title, artist = arg.split(":", 1)
        tracks.append((title.strip(), artist.strip()))
    return tracks


async def main() -> int:
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")

    # Explicit path so the .env is found regardless of the working directory —
    # pydantic-settings resolves a relative env_file against the CWD, which
    # would otherwise make this script work only from the service root.
    settings = Settings(_env_file=os.path.join(ROOT, ".env"))

    print(f"provider: {settings.music_provider}")
    try:
        catalog = build_catalog(settings)
    except (RuntimeError, CatalogError) as exc:
        print(f"\n{exc}\n")
        print("Fill in .env (copy .env.example if you have not), or test "
              "without credentials:\n     python -m pytest tests/ -q")
        return 2

    tracks = parse_args(sys.argv[1:])
    if settings.music_provider in ("musicbrainz", "combined"):
        # One request per second, plus one per distinct artist.
        print(f"note: musicbrainz is rate limited to 1 req/s; "
              f"this will take roughly {len(tracks) * 2}s\n")

    print(f"looking up {len(tracks)} tracks...\n")
    try:
        async with catalog as cat:  # type: ignore[attr-defined]
            results = await cat.lookup(tracks)
    except CatalogError as exc:
        print(f"\nFAILED: {exc}")
        return 1

    for r in results:
        if not r.matched:
            print(f"  MISS  {r.query_title} - {r.query_artist}")
            continue
        genres = ", ".join(r.genres) if r.genres else "(none on this artist)"
        tempo = f"{r.tempo:.1f} BPM" if r.tempo else "unavailable"
        year = r.release_year or "?"
        print(f"  OK    {r.title} - {r.artist}  [{year}]")
        print(f"        genres: {genres}")
        print(f"        popularity: {r.popularity}   tempo: {tempo}")

    dist = genre_distribution(results)
    print("\ngenre distribution:")
    if dist:
        for genre, share in sorted(dist.items(), key=lambda kv: -kv[1]):
            print(f"  {share:5.1%}  {genre}")
    else:
        print("  (empty - no artist in this set carried genre tags)")

    matched = [r for r in results if r.matched]
    with_genres = [r for r in matched if r.has_genres]
    with_tempo = [r for r in matched if r.tempo is not None]

    print("\n--- what this tells you ---")
    print(f"  matched:          {len(matched)}/{len(results)}")
    print(f"  carried genres:   {len(with_genres)}/{len(matched) or 1}")
    if with_tempo:
        print(f"  carried tempo:    {len(with_tempo)}/{len(matched)}")
        print("  -> this source CAN serve tempo; average-BPM is available.")
    elif settings.music_provider == "musicbrainz":
        print("  carried tempo:    0")
        print("  -> musicbrainz holds no BPM for recordings, by design.")
    else:
        print("  carried tempo:    0")
        print(
            # ASCII only - this prints to consoles that are not UTF-8.
            "  -> no tempo. If a 403 appeared above, this app was created after\n"
            "     2024-11-27 and cannot read audio features. The average-BPM\n"
            "     signal in 05_PROFILE_AND_MODERATION.md sec 1.1 needs another\n"
            "     source or needs dropping."
        )
    return 0


if __name__ == "__main__":
    raise SystemExit(asyncio.run(main()))

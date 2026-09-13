"""Show what TMDB actually returns, raw.

    python scripts/tmdb_raw.py
    python scripts/tmdb_raw.py "Parasite"
    python scripts/tmdb_raw.py "Parasite" --full

Prints the raw search result, marks which fields the adapter currently uses,
and with --full also fetches /movie/{id} to show the richer fields that are
available but not yet consumed.
"""

from __future__ import annotations

import asyncio
import json
import os
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, ROOT)

import httpx  # noqa: E402

from app.config import Settings  # noqa: E402

API = "https://api.themoviedb.org/3"

#: Fields app/providers/tmdb.py reads from the search result today. Everything
#: else TMDB sends is currently discarded.
USED_BY_ADAPTER = {
    "id",
    "title",
    "release_date",
    "genre_ids",
    "overview",
    "vote_average",
    "vote_count",
}


ATTEMPTS = 6


class Unreachable(RuntimeError):
    pass


async def fetch(client: httpx.AsyncClient, path: str, key: str, **params):
    """One GET, retried hard.

    Six attempts rather than the adapter's three: this connection drops TLS
    handshakes frequently enough that a diagnostic tool giving up is itself
    misleading — you would be looking at a network fault while trying to read
    an API response.
    """
    for attempt in range(ATTEMPTS):
        try:
            resp = await client.get(f"{API}{path}", params={**params, "api_key": key})
            resp.raise_for_status()
            return resp.json()
        except httpx.HTTPError as exc:
            if attempt == ATTEMPTS - 1:
                raise Unreachable(
                    f"{path} unreachable after {ATTEMPTS} attempts "
                    f"({type(exc).__name__}). This is your network, not TMDB."
                ) from exc
            delay = 0.4 * (2**attempt)
            print(
                f"  ({type(exc).__name__}, attempt {attempt + 1}/{ATTEMPTS}, "
                f"retrying in {delay:.1f}s)",
                file=sys.stderr,
            )
            await asyncio.sleep(delay)


def show(label: str, data: dict, mark_used: bool = False) -> None:
    print(f"\n=== {label} ===")
    for k in sorted(data):
        v = data[k]
        if isinstance(v, str) and len(v) > 160:
            v = v[:157] + "..."
        tag = ""
        if mark_used:
            tag = "  <- used" if k in USED_BY_ADAPTER else ""
        print(f"  {k:24} {json.dumps(v, ensure_ascii=False)[:160]}{tag}")


async def main() -> int:
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    full = "--full" in sys.argv

    title = args[0] if args else "Baazigar"
    settings = Settings(_env_file=os.path.join(ROOT, ".env"))

    if not settings.tmdb_api_key:
        print("TMDB_API_KEY is not set in .env")
        return 2

    async with httpx.AsyncClient(timeout=15) as client:
        print(f"searching: {title!r}")
        body = await fetch(client, "/search/movie", settings.tmdb_api_key,
                           query=title, include_adult="false")

        results = body.get("results") or []
        print(f"total_results: {body.get('total_results')}   returned: {len(results)}")

        if not results:
            print("\nno results")
            return 0

        print("\ntop 3 by TMDB relevance (the adapter takes the first):")
        for i, r in enumerate(results[:3]):
            year = (r.get("release_date") or "????")[:4]
            print(f"  [{i}] {r.get('title')} ({year})  "
                  f"popularity={r.get('popularity')}  votes={r.get('vote_count')}")

        show("raw search result [0]", results[0], mark_used=True)

        genres = await fetch(client, "/genre/movie/list", settings.tmdb_api_key,
                             language="en-US")
        gmap = {g["id"]: g["name"] for g in genres.get("genres", [])}
        named = [gmap.get(g, f"?{g}") for g in results[0].get("genre_ids", [])]
        print(f"\n  genre_ids resolved -> {named}")

        if full:
            detail = await fetch(client, f"/movie/{results[0]['id']}",
                                 settings.tmdb_api_key)
            extra = {k: v for k, v in detail.items() if k not in results[0]}
            show("extra fields from /movie/{id} (not currently used)", extra)

    return 0


if __name__ == "__main__":
    raise SystemExit(asyncio.run(main()))

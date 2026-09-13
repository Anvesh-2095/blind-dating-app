"""TMDB adapter tests against a mock transport. No key, no network."""

from __future__ import annotations

import asyncio

import httpx
import pytest

from app.domain.movies import (
    OVERVIEW_CHARS,
    genre_distribution,
    movie_to_text,
    movies_to_texts,
)
from app.providers.music import CatalogError
from app.providers.tmdb import TMDBCatalog

GENRES = [
    {"id": 18, "name": "Drama"},
    {"id": 878, "name": "Science Fiction"},
    {"id": 10749, "name": "Romance"},
]

MOVIES = {
    "Arrival": {
        "id": 329865,
        "title": "Arrival",
        "release_date": "2016-11-10",
        "genre_ids": [18, 878],
        "overview": "Taking place after alien crafts land around the world, an "
        "expert linguist is recruited by the military to determine whether they "
        "come in peace or are a threat.",
        "vote_average": 7.6,
        "vote_count": 18000,
    },
    "Long Synopsis Film": {
        "id": 1,
        "title": "Long Synopsis Film",
        "release_date": "1999-01-01",
        "genre_ids": [18],
        # Comfortably past OVERVIEW_CHARS so the trim path is exercised.
        "overview": (
            "A sprawling account of several families across three generations, "
            "beginning in a coastal town before the war and following each of "
            "their children as they scatter across continents, lose touch, and "
            "slowly find their way back to one another over the decades that "
            "follow, told largely through letters."
        ),
        "vote_average": 6.0,
        "vote_count": 120,
    },
    "In the Mood for Love": {
        "id": 843,
        "title": "In the Mood for Love",
        "release_date": "2000-09-29",
        "genre_ids": [18, 10749],
        "overview": "Two neighbours form a strong bond after both suspect "
        "extramarital activities of their spouses.",
        "vote_average": 8.1,
        "vote_count": 3000,
    },
}


def make_handler(*, status: int = 200, calls: list | None = None):
    def handler(req: httpx.Request) -> httpx.Response:
        if calls is not None:
            calls.append(req.url.path)

        if status != 200:
            return httpx.Response(status, json={"status_message": "nope"})

        if req.url.path == "/3/genre/movie/list":
            return httpx.Response(200, json={"genres": GENRES})

        if req.url.path == "/3/search/movie":
            q = req.url.params["query"]
            if q in MOVIES:
                return httpx.Response(200, json={"results": [MOVIES[q]]})
            return httpx.Response(200, json={"results": []})

        return httpx.Response(404)

    return handler


def run_lookup(titles, **kwargs):
    async def go():
        client = httpx.AsyncClient(transport=httpx.MockTransport(make_handler(**kwargs)))
        async with TMDBCatalog("key", client=client) as cat:
            return await cat.lookup(titles)

    return asyncio.run(go())


def test_resolves_genres_year_and_overview():
    [movie] = run_lookup(["Arrival"])
    assert movie.matched
    assert movie.title == "Arrival"
    assert movie.release_year == 2016
    assert movie.genres == ("Drama", "Science Fiction")
    assert movie.overview.startswith("Taking place after alien crafts")
    assert movie.vote_count == 18000


def test_miss_is_returned_in_position():
    results = run_lookup(["Arrival", "Not A Real Film", "In the Mood for Love"])
    assert [r.matched for r in results] == [True, False, True]
    assert [r.query_title for r in results] == [
        "Arrival",
        "Not A Real Film",
        "In the Mood for Love",
    ]


def test_genre_map_is_fetched_once_for_a_whole_batch():
    """Search returns ids, not names. Refetching the map per title would
    double the request count for a mapping that never changes."""
    calls: list[str] = []

    async def go():
        client = httpx.AsyncClient(
            transport=httpx.MockTransport(make_handler(calls=calls))
        )
        async with TMDBCatalog("key", client=client) as cat:
            await cat.lookup(["Arrival", "In the Mood for Love"])
            await cat.lookup(["Arrival"])

    asyncio.run(go())
    assert calls.count("/3/genre/movie/list") == 1


def test_bad_key_raises_rather_than_degrading():
    """Every later call would fail identically, so a miss would be a lie."""
    with pytest.raises(CatalogError):
        run_lookup(["Arrival"], status=401)


def test_missing_key_rejected_at_construction():
    with pytest.raises(CatalogError):
        TMDBCatalog("")


def test_embedding_text_folds_in_year_genres_and_overview():
    [movie] = run_lookup(["Arrival"])
    text = movie_to_text(movie)
    assert text.startswith("Arrival (2016) - Drama, Science Fiction - ")
    assert "linguist" in text


def test_short_overview_is_left_intact():
    """Arrival's synopsis is under the limit — trimming it would be wrong."""
    [movie] = run_lookup(["Arrival"])
    text = movie_to_text(movie)
    assert text.endswith("threat.")
    assert "..." not in text


def test_long_overview_is_trimmed_at_a_word_boundary():
    """MiniLM truncates at 256 tokens, so an untrimmed synopsis would crowd
    out the title and genres of every film after the first few."""
    [movie] = run_lookup(["Long Synopsis Film"])
    text = movie_to_text(movie)

    assert text.endswith("...")
    # The cut lands on a space, never mid-word.
    assert not text.removesuffix("...").endswith(" ")
    body = text.split(" - ", 2)[2]
    assert len(body) <= OVERVIEW_CHARS + 3  # + the ellipsis


def test_miss_keeps_the_users_own_spelling():
    [movie] = run_lookup(["Sum Weird Film"])
    assert movie_to_text(movie) == "Sum Weird Film"


def test_texts_are_one_per_movie_in_order():
    results = run_lookup(["Arrival", "Not A Real Film"])
    texts = movies_to_texts(results)
    assert len(texts) == 2
    assert texts[1] == "Not A Real Film"


def test_genre_distribution_normalises():
    results = run_lookup(["Arrival", "In the Mood for Love"])
    dist = genre_distribution(results)
    assert sum(dist.values()) == pytest.approx(1.0)
    # Drama appears in both films, the other two once each
    assert dist["Drama"] == pytest.approx(0.5)

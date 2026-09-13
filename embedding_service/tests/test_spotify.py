"""Spotify adapter tests against a mock transport. No credentials, no network.

Uses asyncio.run inside sync tests rather than pytest-asyncio: the adapter's
entry point is a single coroutine, so the extra plugin and its event-loop
configuration would buy nothing.
"""

from __future__ import annotations

import asyncio

import httpx
import pytest

from app.domain.music import genre_distribution
from app.providers.music import CatalogError
from app.providers.spotify import SpotifyCatalog

CATALOG = {
    ("Weird Fishes", "Radiohead"): ("t1", "a1", "Radiohead", 75, "2007-10-10"),
    ("Nightcall", "Kavinsky"): ("t2", "a2", "Kavinsky", 68, "2010-03-01"),
}
GENRES = {"a1": ["art rock", "oxford indie"], "a2": ["synthwave"]}


def make_handler(*, features_status: int = 200, token_status: int = 200, calls=None):
    """Build a mock Spotify. `calls` accumulates paths for assertions."""

    def handler(req: httpx.Request) -> httpx.Response:
        if calls is not None:
            calls.append(req.url.path)

        if req.url.path == "/api/token":
            if token_status != 200:
                return httpx.Response(token_status, json={"error": "bad"})
            return httpx.Response(200, json={"access_token": "tok", "expires_in": 3600})

        if req.url.path == "/v1/search":
            q = req.url.params["q"]
            for (title, artist), (tid, aid, aname, pop, rel) in CATALOG.items():
                if title in q and artist in q:
                    return httpx.Response(
                        200,
                        json={
                            "tracks": {
                                "items": [
                                    {
                                        "id": tid,
                                        "name": title,
                                        "popularity": pop,
                                        "artists": [{"id": aid, "name": aname}],
                                        "album": {"release_date": rel},
                                    }
                                ]
                            }
                        },
                    )
            return httpx.Response(200, json={"tracks": {"items": []}})

        if req.url.path == "/v1/artists":
            ids = req.url.params["ids"].split(",")
            return httpx.Response(
                200,
                json={"artists": [{"id": i, "genres": GENRES.get(i, [])} for i in ids]},
            )

        if req.url.path == "/v1/audio-features":
            if features_status != 200:
                return httpx.Response(features_status, json={"error": "forbidden"})
            ids = req.url.params["ids"].split(",")
            return httpx.Response(
                200,
                json={"audio_features": [{"id": i, "tempo": 120.5} for i in ids]},
            )

        return httpx.Response(404)

    return handler


def run_lookup(tracks, **kwargs):
    async def go():
        client = httpx.AsyncClient(transport=httpx.MockTransport(make_handler(**kwargs)))
        async with SpotifyCatalog("id", "secret", client=client) as cat:
            return await cat.lookup(tracks)

    return asyncio.run(go())


def test_resolves_genres_from_the_artist():
    [track] = run_lookup([("Weird Fishes", "Radiohead")])
    assert track.matched
    assert track.genres == ("art rock", "oxford indie")
    assert track.release_year == 2007
    assert track.popularity == 75


def test_miss_is_returned_in_position_not_dropped():
    """A discarded miss is indistinguishable from a typo or an outage."""
    results = run_lookup(
        [
            ("Weird Fishes", "Radiohead"),
            ("Not A Real Song", "Nobody"),
            ("Nightcall", "Kavinsky"),
        ]
    )
    assert [r.matched for r in results] == [True, False, True]
    assert [r.query_title for r in results] == [
        "Weird Fishes",
        "Not A Real Song",
        "Nightcall",
    ]


def test_tempo_present_when_the_app_may_read_audio_features():
    [track] = run_lookup([("Nightcall", "Kavinsky")], features_status=200)
    assert track.tempo == pytest.approx(120.5)


def test_403_on_audio_features_degrades_to_no_tempo():
    """Apps created after 2024-11-27 cannot read audio features.

    The lookup must still succeed with genres intact — tempo is optional, and
    failing the whole enrichment over it would lose the signal that works.
    """
    results = run_lookup(
        [("Weird Fishes", "Radiohead"), ("Nightcall", "Kavinsky")],
        features_status=403,
    )
    assert all(r.matched for r in results)
    assert all(r.tempo is None for r in results)
    assert results[0].genres  # genres survived


def test_403_stops_further_audio_feature_calls():
    """The restriction is per-app, so retrying it per batch is wasted effort."""
    calls: list[str] = []

    async def go():
        client = httpx.AsyncClient(
            transport=httpx.MockTransport(make_handler(features_status=403, calls=calls))
        )
        async with SpotifyCatalog("id", "secret", client=client) as cat:
            await cat.lookup([("Weird Fishes", "Radiohead")])
            await cat.lookup([("Nightcall", "Kavinsky")])

    asyncio.run(go())
    assert calls.count("/v1/audio-features") == 1


def test_token_is_fetched_once_and_reused():
    calls: list[str] = []

    async def go():
        client = httpx.AsyncClient(
            transport=httpx.MockTransport(make_handler(calls=calls))
        )
        async with SpotifyCatalog("id", "secret", client=client) as cat:
            await cat.lookup([("Weird Fishes", "Radiohead")])
            await cat.lookup([("Nightcall", "Kavinsky")])

    asyncio.run(go())
    assert calls.count("/api/token") == 1


def test_bad_credentials_raise_catalog_error():
    with pytest.raises(CatalogError):
        run_lookup([("Weird Fishes", "Radiohead")], token_status=400)


def test_missing_credentials_rejected_at_construction():
    with pytest.raises(CatalogError):
        SpotifyCatalog("", "")


def test_genre_distribution_normalises_and_ignores_untagged():
    results = run_lookup(
        [("Weird Fishes", "Radiohead"), ("Nightcall", "Kavinsky"), ("X", "Y")]
    )
    dist = genre_distribution(results)
    assert sum(dist.values()) == pytest.approx(1.0)
    # a1 contributes two genres, a2 one; the miss contributes nothing
    assert dist["synthwave"] == pytest.approx(1 / 3)

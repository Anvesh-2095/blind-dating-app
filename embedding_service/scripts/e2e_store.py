"""End-to-end check of POST /v1/profiles/{user_id}/store_embeddings.

    python scripts/e2e_store.py http://127.0.0.1:8765

Runs the real route in-process with every real dependency: Spotify and
MusicBrainz for songs, TMDB for films, model_service for encoding, the image
fetcher, and the Chroma instance. Then reads the stored vectors back from
Chroma to confirm what was written, rather than trusting the response.

The argument is the base URL of an image server. Its host is added to the image
allowlist for this process only; .env is not modified. One image from a host
outside the allowlist is included on purpose, to confirm the SSRF guard rejects
it in the live path and records the rejection instead of failing the profile.

A second pass resubmits the profile without photos, to confirm the old image
vector is removed rather than left behind in the image collection.
"""

from __future__ import annotations

import asyncio
import os
import sys
from urllib.parse import urlparse

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, ROOT)

IMAGE_BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8765"
# Must be set before app.config is imported: get_settings() is cached.
os.environ["IMAGE_ALLOWED_HOSTS"] = urlparse(IMAGE_BASE).hostname or ""

from fastapi.testclient import TestClient  # noqa: E402

from app.config import get_settings  # noqa: E402
from app.storage.chroma_store import ChromaStore  # noqa: E402
from main import create_app  # noqa: E402

USER_ID = "__e2e_user__"

PROFILE = {
    "text": (
        "Weekends are for long walks by the sea and reading science fiction. "
        "I cook badly but enthusiastically. Looking for someone who laughs easily."
    ),
    "songs": [
        {"title": "Weird Fishes", "artist": "Radiohead"},
        {"title": "Nightcall", "artist": "Kavinsky"},
    ],
    "movies": ["Arrival", "In the Mood for Love"],
    "images": [
        f"{IMAGE_BASE}/beach.png",
        f"{IMAGE_BASE}/mountain.png",
        "http://169.254.169.254/latest/meta-data/",  # must be refused
    ],
}


async def open_store(body: dict) -> ChromaStore:
    s = get_settings()
    store = await ChromaStore.connect(
        s.chroma_host,
        s.chroma_port,
        prefix=s.chroma_collection_prefix,
        text_dim=body["text_dim"],
        image_dim=body["image_dim"],
        text_model=body["text_model"],
        image_model=body["image_model"] or "",
    )
    await store.ensure_schema()
    return store


async def read_back(body: dict) -> dict | None:
    store = await open_store(body)
    return await store.get(USER_ID)


async def cleanup(body: dict) -> None:
    store = await open_store(body)
    await store.delete(USER_ID)


def main() -> int:
    url = f"/v1/profiles/{USER_ID}/store_embeddings"
    s = get_settings()
    print(f"chroma: {s.chroma_host}:{s.chroma_port}  prefix={s.chroma_collection_prefix}")
    print(f"image allowlist for this run: {os.environ['IMAGE_ALLOWED_HOSTS']}")
    print("posting profile (MusicBrainz is 1 req/s, expect ~10-20s)...\n")

    with TestClient(create_app()) as client:
        first = client.post(url, json=PROFILE)
        print(f"with photos    -> {first.status_code}")
        if first.status_code != 200:
            print(first.text)
            return 1
        body = first.json()
        second = client.post(url, json=PROFILE)
        print(f"redelivery     -> {second.status_code}")

        stored = asyncio.run(read_back(body))

        no_photos = {**PROFILE, "images": []}
        third = client.post(url, json=no_photos)
        print(f"photos removed -> {third.status_code}")
        after_removal = asyncio.run(read_back(body))

    print("\nstored (first pass):")
    if stored:
        for k in ("has_image", "text_model", "image_model", "songs_resolved",
                  "movies_resolved", "images_embedded", "failures"):
            print(f"  {k:16} {stored.get(k)}")
        print(f"  {'dims':16} combined={len(stored['embedding'])} "
              f"text={len(stored['text_embedding'])} "
              f"image={len(stored['image_embedding']) if stored['image_embedding'] else None}")

    checks = [
        ("stored in chroma", stored is not None),
        ("combined = text + image width",
         stored and len(stored["embedding"]) == body["text_dim"] + body["image_dim"]),
        ("text vector 384-d", stored and len(stored["text_embedding"]) == 384),
        ("image vector 512-d", stored and stored["image_embedding"] and len(stored["image_embedding"]) == 512),
        ("both allowed images embedded", body["images_embedded"] == 2),
        ("metadata-endpoint image refused",
         any("169.254.169.254" in f for f in body["failures"])),
        ("songs and movies resolved", body["songs_resolved"] >= 1 and body["movies_resolved"] >= 1),
        ("redelivery accepted", second.status_code == 200),
        ("resubmit without photos accepted", third.status_code == 200),
        ("old image vector removed after photos deleted",
         after_removal is not None and after_removal["image_embedding"] is None),
        ("text vector still present after photos deleted",
         after_removal is not None and after_removal["text_embedding"] is not None),
    ]
    print()
    for label, ok in checks:
        print(f"  [{'PASS' if ok else 'FAIL'}] {label}")

    asyncio.run(cleanup(body))
    print(f"\ncleaned up {USER_ID} from all collections")

    passed = sum(bool(ok) for _, ok in checks)
    print(f"{passed}/{len(checks)} checks passed")
    return 0 if passed == len(checks) else 1


if __name__ == "__main__":
    sys.exit(main())

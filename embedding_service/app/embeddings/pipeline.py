"""Builds one profile's embedding: enrich, encode, pool, concatenate.

    songs  -> music catalogue  -> "Title - Artist - genres"      ┐
    movies -> TMDB             -> "Title (Year) - genres - plot" ├─ text encoder ─ pool per source ─ average ─┐
    text   -> chunked          -> "...", "..."                    ┘                                          ├─ concat
    images -> fetched bytes    -> image encoder ──────────────────────────────── pool ───────────────────────┘

Takes primitives rather than the API's request model, so the pipeline has no
knowledge of the wire format and can be driven from a route, a test or a
backfill script identically.
"""

from __future__ import annotations

import asyncio
import logging
import re
from dataclasses import dataclass, field

from ..domain.movies import MovieMetadata, movies_to_texts
from ..domain.music import tracks_to_texts
from ..domain.profile_embedding import (
    EmbeddingShapeError,
    ProfileEmbedding,
    combine_sources,
    concatenate,
    mean_pool,
)
from ..providers.movies import MovieCatalog
from ..providers.music import MusicCatalog
from .images import ImageFetcher
from .model_client import ModelClient, ModelServiceError

logger = logging.getLogger(__name__)


class EmptyProfileError(ValueError):
    """Nothing in the profile can produce a text embedding."""


@dataclass(frozen=True)
class ProfileInput:
    text: str = ""
    images: list[str] = field(default_factory=list)
    movies: list[str] = field(default_factory=list)
    songs: list[tuple[str, str]] = field(default_factory=list)


def chunk_text(text: str, max_chars: int) -> list[str]:
    """Split free text into pieces the encoder will not truncate.

    MiniLM stops reading at 256 tokens. A profile answer of a few thousand
    characters encoded as one string would have everything past the first
    paragraph or so silently discarded — and the encoder raises no error, it
    just returns a vector describing the opening. Chunking on sentence
    boundaries keeps each piece whole enough to mean something.
    """
    text = text.strip()
    if not text:
        return []

    sentences = re.split(r"(?<=[.!?])\s+", text)
    chunks: list[str] = []
    current = ""

    for sentence in sentences:
        # A single sentence longer than the limit has no boundary to respect,
        # so it is split on whitespace rather than allowed through whole.
        for piece in _split_long(sentence, max_chars):
            if not current:
                current = piece
            elif len(current) + 1 + len(piece) <= max_chars:
                current = f"{current} {piece}"
            else:
                chunks.append(current)
                current = piece

    if current:
        chunks.append(current)
    return chunks


def _split_long(sentence: str, max_chars: int) -> list[str]:
    if len(sentence) <= max_chars:
        return [sentence]

    pieces, current = [], ""
    for word in sentence.split():
        if not current:
            current = word
        elif len(current) + 1 + len(word) <= max_chars:
            current = f"{current} {word}"
        else:
            pieces.append(current)
            current = word
    if current:
        pieces.append(current)
    return pieces


@dataclass
class Pipeline:
    music: MusicCatalog
    movies: MovieCatalog
    models: ModelClient
    images: ImageFetcher
    #: Widths as reported by model_service at startup, never configured —
    #: a hardcoded width that disagrees with the loaded model is undetectable
    #: until the INSERT fails or, worse, match quality quietly degrades.
    text_dim: int
    image_dim: int
    text_chunk_chars: int = 500

    async def run(self, user_id: str, inp: ProfileInput) -> ProfileEmbedding:
        failures: list[str] = []

        # Everything that waits on a network runs at once: two catalogues and
        # every image download are independent of each other. The music path
        # is the slow one (MusicBrainz at 1 req/s), so running the rest
        # alongside it rather than after it is most of the achievable speedup.
        (song_texts, songs_resolved), (movie_texts, movies_resolved), fetched = (
            await asyncio.gather(
                self._songs(inp.songs, failures),
                self._movies(inp.movies, failures),
                self._fetch_images(inp.images, failures),
            )
        )

        profile_chunks = chunk_text(inp.text, self.text_chunk_chars)

        sources = {
            "songs": song_texts,
            "movies": movie_texts,
            "profile": profile_chunks,
        }
        if not any(sources.values()):
            raise EmptyProfileError(
                "profile has no songs, movies or text; a text embedding cannot be built"
            )

        # Text before images, deliberately. If model_service is down this is
        # where it surfaces, as an exception the route maps to 503 — so by the
        # time images are encoded the service is known to be up, and a failed
        # image batch can be read as a bad input rather than an outage.
        text_by_source, text_model = await self._embed_text(sources)
        text_vec = combine_sources(text_by_source)
        if len(text_vec) != self.text_dim:
            raise EmbeddingShapeError(
                f"text encoder returned {len(text_vec)}-d, expected {self.text_dim}-d"
            )

        image_vec, image_model, embedded = await self._embed_images(fetched, failures)

        return ProfileEmbedding(
            user_id=user_id,
            embedding=concatenate(text_vec, image_vec, self.image_dim),
            text_embedding=text_vec,
            image_embedding=image_vec,
            text_model=text_model,
            image_model=image_model,
            song_count=len(inp.songs),
            songs_resolved=songs_resolved,
            movie_count=len(inp.movies),
            movies_resolved=movies_resolved,
            text_chunks=len(profile_chunks),
            image_count=len(inp.images),
            images_embedded=embedded,
            failures=failures,
        )

    async def _songs(
        self, songs: list[tuple[str, str]], failures: list[str]
    ) -> tuple[list[str], int]:
        if not songs:
            return [], 0
        try:
            tracks = await self.music.lookup(songs)
        except Exception as exc:
            # Degrade to the names the user typed. Songs without genres still
            # carry signal through the encoder; songs dropped carry none.
            logger.warning("music catalogue failed, using raw titles: %s", exc)
            failures.append(f"music catalogue unavailable: {exc}")
            return [f"{title} - {artist}" for title, artist in songs], 0

        return tracks_to_texts(tracks), sum(1 for t in tracks if t.matched)

    async def _movies(
        self, titles: list[str], failures: list[str]
    ) -> tuple[list[str], int]:
        if not titles:
            return [], 0
        try:
            films: list[MovieMetadata] = await self.movies.lookup(titles)
        except Exception as exc:
            logger.warning("movie catalogue failed, using raw titles: %s", exc)
            failures.append(f"movie catalogue unavailable: {exc}")
            return list(titles), 0

        # A plain miss is an answer; an errored lookup is not. Only the latter
        # is a failure worth recording against the profile.
        failures.extend(
            f"movie lookup failed: {m.query_title} ({m.error})"
            for m in films
            if m.error
        )
        return movies_to_texts(films), sum(1 for m in films if m.matched)

    async def _fetch_images(
        self, locations: list[str], failures: list[str]
    ) -> list[tuple[str, str]]:
        """Download every image concurrently. Returns (location, base64) pairs."""
        if not locations:
            return []

        results = await asyncio.gather(
            *(self.images.fetch_b64(loc) for loc in locations),
            return_exceptions=True,
        )
        fetched = []
        for loc, result in zip(locations, results):
            if isinstance(result, BaseException):
                failures.append(f"image not fetched: {result}")
            else:
                fetched.append((loc, result))
        return fetched

    async def _embed_text(
        self, sources: dict[str, list[str]]
    ) -> tuple[dict[str, list[list[float]]], str]:
        """Encode all sources in one batched round trip, then split back.

        One call rather than one per source: the encoder's throughput comes
        from batching, and the spans recorded here are what let the flat
        result be divided back into its sources without guessing.
        """
        flat: list[str] = []
        spans: dict[str, tuple[int, int]] = {}
        for name, texts in sources.items():
            spans[name] = (len(flat), len(flat) + len(texts))
            flat.extend(texts)

        vectors, model = await self.models.embed_text(flat)
        return {name: vectors[a:b] for name, (a, b) in spans.items()}, model

    async def _embed_images(
        self, fetched: list[tuple[str, str]], failures: list[str]
    ) -> tuple[list[float] | None, str | None, int]:
        if not fetched:
            return None, None, 0

        try:
            vectors, model = await self.models.embed_images([b64 for _, b64 in fetched])
        except ModelServiceError:
            # model_service rejects a whole batch when any one image is
            # unreadable. Retrying individually isolates the bad one, so one
            # corrupt upload costs that photo rather than all of them.
            vectors, model = [], None
            for loc, b64 in fetched:
                try:
                    vec, model = await self.models.embed_images([b64])
                    vectors.extend(vec)
                except ModelServiceError as exc:
                    failures.append(f"image rejected by encoder: {loc} ({exc})")

        if not vectors:
            return None, model, 0
        return mean_pool(vectors), model, len(vectors)

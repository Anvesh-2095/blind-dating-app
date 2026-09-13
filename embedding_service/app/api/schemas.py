"""Request and response shapes for the HTTP surface.

Kept separate from the domain types on purpose: these describe the wire, and
the wire changes for reasons that have nothing to do with the model (a client
renames a field, a caller needs an extra hint). Letting a domain type double as
a request body couples the two and makes every wire change a domain change.
"""

from __future__ import annotations

from pydantic import BaseModel, Field, field_validator


class Song(BaseModel):
    """A track, as the user named it.

    Title and artist travel together rather than as two parallel lists: a
    client that omits one artist shifts every subsequent pairing by one, and
    the resulting profile is wrong in a way nothing downstream can detect.
    """

    title: str = Field(min_length=1, max_length=300)
    artist: str = Field(min_length=1, max_length=300)


class ProfileContent(BaseModel):
    """Everything a user supplies at profile creation.

    Field names describe what the user gave us, not which category it feeds —
    the mapping from content to trait category belongs to the service, and a
    client that hardcoded `cinema` would break when that mapping is retuned.
    """

    #: Free-text answers to the subjective prompts, joined by the client.
    #: Feeds the TEXT categories (date_idea, affection).
    text: str = Field(default="", max_length=8000)

    #: Locations of the user's photos — object-storage keys or URLs. This
    #: service never fetches bytes during a request; see the note in routes.py.
    images: list[str] = Field(default_factory=list, max_length=20)

    #: Film titles. Feeds `cinema`.
    movies: list[str] = Field(default_factory=list, max_length=100)

    #: Tracks. Feeds `music`.
    songs: list[Song] = Field(default_factory=list, max_length=100)

    @field_validator("text")
    @classmethod
    def strip_text(cls, v: str) -> str:
        return v.strip()

    @field_validator("images", "movies")
    @classmethod
    def drop_blanks(cls, v: list[str]) -> list[str]:
        """Blank entries are a client bug, not content.

        Dropped rather than rejected: a trailing empty row in a form is a
        normal thing for a UI to send, and failing the whole request over one
        would be hostile. Genuinely empty input is reported back in the
        response instead.
        """
        return [item.strip() for item in v if item and item.strip()]


class StoredEmbeddingResponse(BaseModel):
    """What was stored for a profile. The vector itself is not echoed back.

    The caller is a queue worker that needs to know the write succeeded and
    how complete it was — not several hundred floats it has no use for. The counts are
    what let it decide whether a partially-embedded profile is worth retrying.
    """

    user_id: str
    dim: int
    text_dim: int
    image_dim: int
    #: False when no image could be fetched or encoded; the image half of the
    #: stored vector is then zeros, which depresses cosine against profiles
    #: that do have one.
    has_image_embedding: bool
    text_model: str
    image_model: str | None

    song_count: int
    songs_resolved: int
    movie_count: int
    movies_resolved: int
    text_chunks: int
    image_count: int
    images_embedded: int

    #: Items that could not be processed. Non-empty means the stored vector was
    #: built from part of the profile, not all of it.
    failures: list[str]


class CategoryPlan(BaseModel):
    """What the service intends to build from the submitted content."""

    category: str
    source: str
    #: Keys this category will occupy in the engine's `vectors` map. Usually
    #: the category name; `chat_style` expands to two (04 §6.2).
    payload_keys: list[str]
    #: How many pieces of content feed it. Zero means the user skipped it, and
    #: the category stays absent rather than being filled with a default.
    item_count: int


class AcceptedResponse(BaseModel):
    """Acknowledges content and reports what it maps to.

    Deliberately does not return vectors: encoding is asynchronous work, and a
    caller that learned to expect vectors in this response would have to change
    when it moves off the request path.
    """

    user_id: str
    categories: list[CategoryPlan]
    #: Content that arrived but has no category to feed. Surfaced rather than
    #: silently dropped — a client sending data nothing consumes should find
    #: out from the response, not from a vector that never appears.
    unmapped: list[str]

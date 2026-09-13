"""Maps submitted content onto trait categories.

This is the one place that knows "movies feed cinema". Keeping it out of the
HTTP layer means the mapping can be retuned without touching a route, and out
of the encoders means an encoder never needs to know where its input came from.
"""

from __future__ import annotations

from dataclasses import dataclass, field

from .categories import BY_NAME, Category, Source


@dataclass(frozen=True)
class CategoryContent:
    """One category and the normalised strings that will be encoded for it."""

    category: Category
    items: tuple[str, ...]


@dataclass
class MappingResult:
    mapped: list[CategoryContent] = field(default_factory=list)
    #: Submitted content with no category to feed. Reported, never discarded
    #: quietly — content that reaches a service and influences nothing is a
    #: bug in either the client or the mapping, and silence hides which.
    unmapped: list[str] = field(default_factory=list)


def song_to_text(title: str, artist: str) -> str:
    """Canonical single-string form of a track.

    The encoder takes strings, so the pairing has to collapse somewhere. Doing
    it here rather than in the caller means one definition of the separator:
    if this ever changes, previously fitted projections see a different input
    distribution, so it is a deliberate, versioned decision rather than an
    incidental format choice scattered across call sites.
    """
    return f"{title} — {artist}"


def map_content(
    *,
    text: str,
    movies: list[str],
    songs: list[tuple[str, str]],
    images: list[str],
) -> MappingResult:
    """Route each kind of submitted content to the category it feeds.

    Categories with no content are omitted entirely rather than included empty.
    That absence is the whole point: it becomes a missing key in the queue
    payload, which is how the engine sees I_k = 0 and renormalises the
    remaining weights (04 §6.2). An empty-but-present category would instead
    pull its weight into the denominator and depress every score the user gets.
    """
    result = MappingResult()

    if movies:
        result.mapped.append(
            CategoryContent(BY_NAME["cinema"], tuple(movies))
        )

    if songs:
        result.mapped.append(
            CategoryContent(
                BY_NAME["music"],
                tuple(song_to_text(title, artist) for title, artist in songs),
            )
        )

    if text:
        # Both subjective categories currently receive the same blob, because
        # the request carries one `text` field rather than one per prompt.
        # Encoding it twice would produce two identical vectors and two
        # identical cosine terms, inflating the subjective signal's influence
        # without adding information — so it is attributed to the categories
        # here, and the encoder is what must eventually receive them apart.
        for name in ("date_idea", "affection"):
            result.mapped.append(CategoryContent(BY_NAME[name], (text,)))

    # Images have no trait category. The seven categories (04 §3.3) cover
    # taste and conversational style; appearance is not among them, and in a
    # product that keeps photos locked until reveal, adding one is a product
    # and consent decision rather than a mapping change.
    if images:
        result.unmapped.extend(images)

    return result


def sources_present(result: MappingResult) -> set[Source]:
    """Which encoder families this content needs. Drives what gets loaded."""
    return {cc.category.source for cc in result.mapped}

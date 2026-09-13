"""The stored profile embedding, and the vector arithmetic that builds it.

Pure Python, no numpy: the vectors are a few hundred floats, the operations
are sums and a square root, and keeping the domain free of a C extension means
these functions test instantly and read plainly.
"""

from __future__ import annotations

import math
from dataclasses import dataclass, field


class EmbeddingShapeError(ValueError):
    """Vectors that cannot be combined — wrong width, or nothing to combine."""


def l2_normalize(vec: list[float]) -> list[float]:
    """Scale to unit length. A zero vector is returned unchanged.

    Normalising after every pooling step is what keeps the parts comparable:
    the mean of unit vectors is shorter than unit length, and by an amount that
    depends on how much they disagree. Left unnormalised, a user whose tracks
    are stylistically varied would get a *shorter* music vector than one whose
    tracks are uniform, and cosine comparisons would quietly reward uniformity.
    """
    norm = math.sqrt(sum(x * x for x in vec))
    if norm == 0.0:
        return vec
    return [x / norm for x in vec]


def mean_pool(vectors: list[list[float]]) -> list[float]:
    """Element-wise mean, renormalised."""
    if not vectors:
        raise EmbeddingShapeError("cannot pool zero vectors")

    width = len(vectors[0])
    if any(len(v) != width for v in vectors):
        raise EmbeddingShapeError(
            f"cannot pool vectors of differing width: "
            f"{sorted({len(v) for v in vectors})}"
        )

    sums = [0.0] * width
    for v in vectors:
        for i, x in enumerate(v):
            sums[i] += x
    return l2_normalize([s / len(vectors) for s in sums])


def combine_sources(sources: dict[str, list[list[float]]]) -> list[float]:
    """Pool within each source, then give every present source equal weight.

    Two-level rather than pooling everything flat. Flat pooling weights a
    source by how many items it contributed, so a user who listed forty songs
    and wrote one paragraph about themselves would have that paragraph reduced
    to a fortieth of their text vector — the part they wrote deliberately,
    drowned by the part they filled in by tapping. Pooling per source first
    means each kind of evidence gets one vote regardless of volume.

    Sources with no items are skipped, not averaged in as zeros, for the same
    reason as I_k in the matching formula: a user who lists no films has not
    expressed a neutral taste in film.
    """
    pooled = [mean_pool(items) for items in sources.values() if items]
    if not pooled:
        raise EmbeddingShapeError("no source contained any vectors")
    return mean_pool(pooled)


def concatenate(text: list[float], image: list[float] | None, image_dim: int) -> list[float]:
    """Join text and image halves into one fixed-width vector.

    A user with no photos gets zeros in the image half, because the stored
    column has a fixed width. Worth knowing what that does downstream: both
    halves are unit length, so a text-only vector has norm 1 while a text+image
    vector has norm sqrt(2). Cosine between the two therefore caps the text
    agreement at about 0.71 — users without photos score systematically lower
    against users with them. `image_embedding` is stored separately and is NULL
    in that case precisely so a matcher can detect it and compare halves
    individually instead.
    """
    if image is None:
        return list(text) + [0.0] * image_dim
    if len(image) != image_dim:
        raise EmbeddingShapeError(
            f"image vector is {len(image)}-d, expected {image_dim}-d"
        )
    return list(text) + list(image)


@dataclass(frozen=True)
class ProfileEmbedding:
    """One user's stored embedding, with enough provenance to trust it later."""

    user_id: str

    #: Text and image halves, concatenated. Fixed width: text_dim + image_dim.
    embedding: list[float]

    text_embedding: list[float]
    #: None when the user supplied no usable images. Distinct from a zero
    #: vector, which is what the concatenated form has to use instead.
    image_embedding: list[float] | None

    #: Which models produced this. Vectors from different models live in
    #: different spaces and cosine between them is meaningless — without this
    #: recorded, swapping MiniLM for another encoder silently poisons every
    #: comparison against rows written before the change.
    text_model: str
    image_model: str | None

    song_count: int = 0
    songs_resolved: int = 0
    movie_count: int = 0
    movies_resolved: int = 0
    text_chunks: int = 0
    image_count: int = 0
    images_embedded: int = 0

    #: Items that could not be processed, with the reason. Stored rather than
    #: logged and forgotten: a profile embedded from half its content looks
    #: identical to a complete one unless this travels with it.
    failures: list[str] = field(default_factory=list)

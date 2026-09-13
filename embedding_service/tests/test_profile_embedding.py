"""Vector arithmetic and text chunking. Pure functions, no I/O."""

from __future__ import annotations

import math

import pytest

from app.domain.profile_embedding import (
    EmbeddingShapeError,
    combine_sources,
    concatenate,
    l2_normalize,
    mean_pool,
)
from app.embeddings.pipeline import chunk_text


def norm(v):
    return math.sqrt(sum(x * x for x in v))


def cosine(a, b):
    return sum(x * y for x, y in zip(a, b)) / (norm(a) * norm(b))


def test_l2_normalize_gives_unit_length():
    assert norm(l2_normalize([3.0, 4.0])) == pytest.approx(1.0)


def test_l2_normalize_leaves_zero_vector_alone():
    assert l2_normalize([0.0, 0.0]) == [0.0, 0.0]


def test_mean_pool_is_renormalised():
    """The mean of disagreeing unit vectors is shorter than unit length."""
    pooled = mean_pool([[1.0, 0.0], [0.0, 1.0]])
    assert norm(pooled) == pytest.approx(1.0)


def test_mean_pool_rejects_mixed_widths():
    with pytest.raises(EmbeddingShapeError):
        mean_pool([[1.0, 0.0], [1.0, 0.0, 0.0]])


def test_mean_pool_rejects_empty():
    with pytest.raises(EmbeddingShapeError):
        mean_pool([])


def test_each_source_gets_one_vote_regardless_of_item_count():
    """Forty songs must not drown out the paragraph a user wrote."""
    songs = [[1.0, 0.0]] * 40
    profile = [[0.0, 1.0]]

    combined = combine_sources({"songs": songs, "profile": profile})

    # Equal weight means the result sits exactly between the two sources.
    assert cosine(combined, [1.0, 0.0]) == pytest.approx(cosine(combined, [0.0, 1.0]))


def test_empty_sources_are_skipped_not_averaged_as_zero():
    """No films listed is not a neutral taste in film."""
    with_empty = combine_sources({"songs": [[1.0, 0.0]], "movies": []})
    without = combine_sources({"songs": [[1.0, 0.0]]})
    assert with_empty == pytest.approx(without)


def test_combine_sources_rejects_all_empty():
    with pytest.raises(EmbeddingShapeError):
        combine_sources({"songs": [], "movies": []})


def test_concatenate_zero_fills_missing_image_half():
    out = concatenate([1.0, 0.0], None, image_dim=3)
    assert out == [1.0, 0.0, 0.0, 0.0, 0.0]


def test_concatenate_rejects_wrong_image_width():
    with pytest.raises(EmbeddingShapeError):
        concatenate([1.0, 0.0], [1.0, 0.0], image_dim=3)


def test_missing_image_depresses_cosine_as_documented():
    """Pinned because it is a real consequence of concatenation, not a bug to
    fix silently: identical text, one side lacking an image, caps at ~0.71."""
    text = l2_normalize([1.0, 1.0])
    image = l2_normalize([1.0, 0.0, 0.0])
    with_img = concatenate(text, image, 3)
    without_img = concatenate(text, None, 3)
    assert cosine(with_img, without_img) == pytest.approx(1 / math.sqrt(2))


def test_short_text_is_one_chunk():
    assert chunk_text("Hello there.", 500) == ["Hello there."]


def test_empty_text_is_no_chunks():
    assert chunk_text("   ", 500) == []


def test_long_text_chunks_respect_the_limit_and_lose_nothing():
    text = " ".join(f"Sentence number {i} is here." for i in range(200))
    chunks = chunk_text(text, 120)

    assert all(len(c) <= 120 for c in chunks)
    assert " ".join(chunks).split() == text.split()


def test_single_overlong_sentence_is_split_on_whitespace():
    sentence = " ".join(["word"] * 300)  # no sentence boundary to use
    chunks = chunk_text(sentence, 100)
    assert len(chunks) > 1
    assert all(len(c) <= 100 for c in chunks)

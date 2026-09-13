"""Trait categories and their content sources.

The authority on which categories *count for matching* is the engine's
CATEGORY_WEIGHTS, not this module (04 §3.3). A category here that the engine
has no weight for is simply ignored; a weighted category absent from a user's
vectors is missing data — exactly I_k = 0 in the scoring formula (04 §6.2).

This module therefore describes what this service can *produce*, and says
nothing about how much any of it is worth.
"""

from __future__ import annotations

from dataclasses import dataclass
from enum import Enum


class Source(str, Enum):
    """Where a category's signal comes from.

    The distinction is operational, not cosmetic: each source has a different
    trigger, a different encoder, and a different privacy posture.
    """

    #: Structured tag selections — genre, era, tempo. Encoded by projection
    #: from a fixed vocabulary, not by a language model.
    TAGS = "tags"

    #: Free-text answers to subjective prompts. Encoded by a sentence model.
    TEXT = "text"

    #: Observed conversational behaviour, derived from telemetry aggregates.
    #: Never from message text — see the note in CATEGORIES below.
    BEHAVIOUR = "behaviour"


@dataclass(frozen=True)
class Category:
    name: str
    source: Source
    #: Dual-sided categories are scored as "does A's style suit what B likes",
    #: which needs two stored vectors rather than one (04 §6.2).
    dual_sided: bool = False


# The seven categories as of the 2026-09-12 amendment to 04 §3.3, which added
# `affection` alongside `date_idea`.
CATEGORIES: tuple[Category, ...] = (
    Category("music", Source.TAGS),
    Category("books", Source.TAGS),
    Category("cinema", Source.TAGS),
    Category("travel", Source.TAGS),
    Category("date_idea", Source.TEXT),
    Category("affection", Source.TEXT),
    # chat_style is the only category this service does not build at
    # registration: a new user has no conversational history, so it stays
    # absent until telemetry exists. That absence is load-bearing — it is what
    # drives I_chat_style = 0 and lets the remaining categories renormalise,
    # rather than scoring a new user against a neutral vector they never chose.
    Category("chat_style", Source.BEHAVIOUR, dual_sided=True),
)

CATEGORY_NAMES: frozenset[str] = frozenset(c.name for c in CATEGORIES)

BY_NAME: dict[str, Category] = {c.name: c for c in CATEGORIES}

#: The two vectors a dual-sided category stores, and the keys the queue payload
#: uses for them (04 §6.2 reads `chat_own` and `chat_pref`, not `chat_style`).
DUAL_SIDED_KEYS: dict[str, tuple[str, str]] = {
    "chat_style": ("chat_own", "chat_pref"),
}


def payload_keys(category: str) -> tuple[str, ...]:
    """The key(s) this category occupies in the engine's `vectors` map.

    Single-sided categories map to themselves. `chat_style` expands into the
    pair the scorer actually reads, which is why the engine's weight key and
    its vector keys are deliberately not the same string.
    """
    if category in DUAL_SIDED_KEYS:
        return DUAL_SIDED_KEYS[category]
    return (category,)

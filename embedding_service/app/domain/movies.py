"""What a movie catalogue lookup returns.

Mirrors `music.py` deliberately: the two enrichment paths differ in vendor and
in what is available, not in shape, and a caller that has handled one should
recognise the other immediately.
"""

from __future__ import annotations

from dataclasses import dataclass

#: Genres kept per film when building embedding text. Films carry far fewer
#: genre labels than MusicBrainz artists carry tags — three is typical, so this
#: cap rarely binds. It exists for the same reason as the music one: no single
#: title should contribute a disproportionate share of a user's cinema text.
MAX_GENRES_PER_MOVIE = 4

#: Characters of plot overview folded into the embedding text.
#:
#: MiniLM truncates at 256 tokens, so an untrimmed overview would crowd out the
#: title, year and genres of every film after the first few. Trimmed to roughly
#: a sentence or two, which is where most of the tone and setting lives — the
#: part that actually distinguishes taste — without the plot mechanics that
#: follow.
OVERVIEW_CHARS = 220


@dataclass(frozen=True)
class MovieMetadata:
    """One resolved film, or the record of a failed resolution."""

    query_title: str
    matched: bool

    #: Set when the lookup could not be performed — a connection failure, a
    #: timeout, a 5xx. Distinct from `matched=False` with no error, which means
    #: the catalogue answered and genuinely has no such film.
    #:
    #: Conflating the two silently corrupts a profile: a film dropped because
    #: the network blinked is indistinguishable from one the user invented, so
    #: their taste quietly shrinks by however many requests happened to fail.
    #: Callers that persist results should treat an errored entry as retryable
    #: rather than as an answer.
    error: str | None = None

    movie_id: int | None = None
    title: str | None = None
    release_year: int | None = None

    genres: tuple[str, ...] = ()

    #: Plot synopsis. Included in the embedding text because it carries tone
    #: and setting that genre labels flatten away — "Drama" covers both a
    #: courtroom thriller and a quiet family study.
    overview: str | None = None

    #: TMDB's 0-10 community rating, and how many votes back it. Kept together
    #: because the rating alone is misleading: 10.0 from four voters says
    #: nothing, and treating it as equal to 8.2 from forty thousand would make
    #: obscure films look universally beloved.
    vote_average: float | None = None
    vote_count: int | None = None

    @property
    def has_genres(self) -> bool:
        return bool(self.genres)


def movie_to_text(meta: MovieMetadata) -> str:
    """The string that represents one film to the text encoder.

    Same approach as `track_to_text`: everything folded into prose rather than
    split into categorical features, because the encoder was trained on prose
    and "neo-noir" sits near "neo noir thriller" in that space, while one-hot
    genre labels are equidistant from everything.

    Unresolved titles keep the user's own spelling — a film a catalogue does
    not know still says something about taste.
    """
    if not meta.matched:
        return meta.query_title

    parts = [meta.title or meta.query_title]
    if meta.release_year:
        parts[0] = f"{parts[0]} ({meta.release_year})"
    if meta.genres:
        parts.append(", ".join(meta.genres[:MAX_GENRES_PER_MOVIE]))
    if meta.overview:
        parts.append(_trim(meta.overview, OVERVIEW_CHARS))

    return " - ".join(parts)


def movies_to_texts(movies: list[MovieMetadata]) -> list[str]:
    """One embedding string per film, in the order given."""
    return [movie_to_text(m) for m in movies]


def _trim(text: str, limit: int) -> str:
    """Cut at a word boundary, so the text never ends mid-token."""
    text = text.strip()
    if len(text) <= limit:
        return text
    cut = text[:limit].rsplit(" ", 1)[0]
    return f"{cut}..."


def genre_distribution(movies: list[MovieMetadata]) -> dict[str, float]:
    """Normalised genre shares across a user's films.

    Same contract as the music version: normalised so a user who listed twenty
    films is comparable to one who listed four, and untagged films contribute
    nothing rather than forming an "unknown" bucket that would make two sparse
    profiles look alike on the strength of shared missingness.
    """
    counts: dict[str, int] = {}
    for m in movies:
        for g in m.genres:
            counts[g] = counts.get(g, 0) + 1

    total = sum(counts.values())
    if total == 0:
        return {}
    return {g: n / total for g, n in sorted(counts.items())}

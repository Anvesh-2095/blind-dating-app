"""What a music catalogue lookup returns.

A domain type rather than the provider's raw JSON: Spotify's track object is
large, deeply nested, and shaped by Spotify's concerns. Passing it around would
make every consumer depend on that shape, and swapping providers would then
mean touching all of them instead of one adapter.
"""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class TrackMetadata:
    """One resolved track, or the record of a failed resolution.

    A miss is represented rather than dropped. A user who named five songs and
    got three back has had two silently discarded, and nothing downstream can
    tell whether that was a typo, an obscure track, or a provider outage — all
    of which want different handling.
    """

    #: What we searched for, so callers can correlate results with input.
    query_title: str
    query_artist: str

    matched: bool

    track_id: str | None = None
    title: str | None = None
    artist: str | None = None
    artist_id: str | None = None

    #: Genres come from the *artist*, not the track — Spotify has no track
    #: genre. Frequently empty for smaller artists, which is data sparsity
    #: rather than an error: the category simply carries less signal.
    genres: tuple[str, ...] = ()

    #: 0-100. Useful as a mild prior for how much a shared taste actually says
    #: about two people: agreeing on an obscure artist is more informative than
    #: agreeing on one everybody streams.
    popularity: int | None = None

    release_year: int | None = None

    #: Beats per minute. None whenever the provider will not serve audio
    #: features — see the deprecation note in the Spotify adapter. Callers must
    #: treat absence as normal, not exceptional.
    tempo: float | None = None

    @property
    def has_genres(self) -> bool:
        return bool(self.genres)


#: Genres kept per track when building embedding text.
#:
#: MusicBrainz returns up to ~18 tags for a heavily-tagged artist and one for a
#: sparsely-tagged one. Left uncapped, a single well-documented artist would
#: contribute most of the words in a user's music text and dominate the
#: resulting vector — the taste of whoever MusicBrainz happens to describe
#: best, not the taste of the user. Genres are count-ordered, so taking the
#: first few keeps the consensus ones.
MAX_GENRES_PER_TRACK = 5


def track_to_text(meta: TrackMetadata) -> str:
    """The string that represents one track to the text encoder.

    Genres are folded into the same string rather than kept as a separate
    categorical feature. The encoder was trained on prose, so "synthwave" and
    "french house" carry real semantic proximity to each other and to the
    artists that play them — which a one-hot genre vector throws away, and
    which is exactly the signal that lets two users match on adjacent taste
    rather than on identical labels.

    Falls back to the user's own spelling when a track did not resolve. A miss
    still says something about taste, and dropping it would silently shrink a
    user's music profile to only the tracks a catalogue happened to know.
    """
    if not meta.matched:
        return f"{meta.query_title} - {meta.query_artist}"

    parts = [f"{meta.title} - {meta.artist}"]
    if meta.genres:
        parts.append(", ".join(meta.genres[:MAX_GENRES_PER_TRACK]))
    return " - ".join(parts)


def tracks_to_texts(tracks: list[TrackMetadata]) -> list[str]:
    """One embedding string per track, in the order given."""
    return [track_to_text(t) for t in tracks]


def genre_distribution(tracks: list[TrackMetadata]) -> dict[str, float]:
    """Collapse a user's tracks into a normalised genre distribution.

    This is the form the `music` category wants: not a list of songs, but the
    shape of someone's taste. Normalising means a user who listed 40 tracks and
    one who listed 5 are comparable — without it, the longer list dominates
    every cosine comparison purely by being longer.

    Tracks with no genres contribute nothing rather than being counted as an
    "unknown" bucket, which would otherwise make two users with equally sparse
    data look similar on the strength of their shared missingness.
    """
    counts: dict[str, int] = {}
    for t in tracks:
        for g in t.genres:
            counts[g] = counts.get(g, 0) + 1

    total = sum(counts.values())
    if total == 0:
        return {}
    return {g: n / total for g, n in sorted(counts.items())}

"""Configuration, validated once at boot.

Same posture as `matchmaking/internal/config` (invariant 16): every tunable
value comes from the environment, nothing numeric is hardcoded in business
logic, and an invalid combination fails loudly at startup rather than on the
first request that happens to touch it.
"""

from __future__ import annotations

from functools import lru_cache
from pathlib import Path
from typing import Literal

from pydantic import Field, model_validator
from pydantic_settings import BaseSettings, SettingsConfigDict

#: The service root, derived from this file's location rather than the working
#: directory. pydantic-settings resolves a relative `env_file` against the CWD,
#: so a bare ".env" is found only when the process happens to start in the
#: service root — running `python scripts/try_one.py` from inside scripts/
#: silently loads no settings at all and fails as though nothing were
#: configured.
SERVICE_ROOT = Path(__file__).resolve().parent.parent

# The engine's payload budget, from 04 §3.5. A category at 128 dims costs
# ~1.7 KB per user as JSON floats; seven categories plus `seen` and scalars
# lands near 15 KB, so a 500-user MGET moves ~7 MB every tick. Raw 1536-dim
# embeddings would make that ~10 MB for a *single* category, which is what
# destroys the zero-DB property the payload exists to provide.
MATCH_DIM_MIN = 64
MATCH_DIM_MAX = 128


class Settings(BaseSettings):
    model_config = SettingsConfigDict(
        env_file=SERVICE_ROOT / ".env",
        env_file_encoding="utf-8",
        extra="ignore",
    )

    # --- server ---
    port: int = Field(default=8000, ge=1, le=65535)
    log_level: str = Field(default="INFO")

    # --- encoders ---
    #: Sentence model for TEXT categories. Its native output width must match
    #: `raw_dim`; a mismatch is caught at startup by the encoder, not here,
    #: because only the loaded model knows its true width.
    text_model: str = Field(default="sentence-transformers/all-MiniLM-L6-v2")

    #: Native width of the text encoder's output. This is what goes to
    #: pgvector for semantic retrieval — never to the queue payload.
    raw_dim: int = Field(default=384, ge=1)

    # --- reduction ---
    #: Width of the reduced *match vector*, the only form the Go engine sees.
    #: Bounded by §3.5 rather than left free: this single number is what keeps
    #: the engine's per-tick MGET inside its budget.
    match_dim: int = Field(default=128, ge=MATCH_DIM_MIN, le=MATCH_DIM_MAX)

    #: Where the fitted projection lives. Absent means the service can encode
    #: but cannot reduce, which is a startup error for any path that produces
    #: match vectors — see `require_projection`.
    projection_path: str = Field(default="")

    # --- music catalogue ---
    #: Which MusicCatalog implementation to construct.
    #:
    #: "combined" is the working default: Spotify resolves identity (better
    #: search, canonical titles, year, popularity) and MusicBrainz supplies
    #: genres, which Spotify no longer serves to apps created after
    #: 2024-11-27. The single-source options remain for testing each half.
    music_provider: Literal["combined", "spotify", "musicbrainz"] = "combined"

    spotify_client_id: str = Field(default="")
    spotify_client_secret: str = Field(default="")

    #: MusicBrainz blocks requests without an identifying User-Agent, and
    #: rate-limits generic ones across the whole app. Must name the
    #: application and a contact: "BlindDate/0.1 ( you@example.com )".
    musicbrainz_user_agent: str = Field(default="")

    #: TMDB, for film metadata. Free key from
    #: https://www.themoviedb.org/settings/api (v3 auth).
    tmdb_api_key: str = Field(default="")

    # --- embedding pipeline ---
    model_service_url: str = Field(default="http://localhost:8100")

    #: Hosts profile photos may be fetched from, comma-separated. Empty means
    #: no image is fetched at all — fail closed, because this is a server-side
    #: fetch of user-supplied URLs and an open default is an SSRF hole.
    image_allowed_hosts: str = Field(default="")

    image_max_bytes: int = Field(default=10 * 1024 * 1024, ge=1024)

    #: Characters per chunk of free text. Well under MiniLM's 256-token window
    #: so a chunk is never silently truncated by the encoder.
    text_chunk_chars: int = Field(default=500, ge=50)

    @property
    def allowed_image_hosts(self) -> set[str]:
        return {h.strip().lower() for h in self.image_allowed_hosts.split(",") if h.strip()}

    # --- job queue ---
    redis_url: str = Field(default="redis://localhost:6379/0")

    #: Dotted names rather than colons: Redis key namespacing uses ":" by
    #: convention, and a stream is a key. Keeping the separators distinct makes
    #: `KEYS chat:*` style debugging unambiguous.
    stream_content: str = Field(default="profile.content.submitted")
    stream_dead: str = Field(default="profile.content.dead")
    consumer_group: str = Field(default="embedders")

    #: Redeliveries before a job is parked. Distinguishes a worker that crashed
    #: (succeeds on retry) from a job that kills workers (never will).
    max_deliveries: int = Field(default=5, ge=1)

    #: How long an entry may sit unacknowledged before another worker may
    #: reclaim it. Must exceed the longest legitimate job: a profile with 20
    #: songs spends ~40s in MusicBrainz alone, and reclaiming mid-flight would
    #: have two workers doing the same work.
    reclaim_idle_ms: int = Field(default=300_000, ge=1000)

    # --- vector store ---
    #: The Chroma instance embeddings are written to. Postgres is the profile
    #: service's store; this service holds no relational data.
    chroma_host: str = Field(default="localhost")
    #: 8001 rather than Chroma's default 8000, which is this service's own port.
    chroma_port: int = Field(default=8001, ge=1, le=65535)
    #: Collections are named <prefix>combined, <prefix>text and <prefix>image.
    #: Changing the prefix is how to re-embed into fresh collections after an
    #: encoder change, without touching vectors built by the old one.
    chroma_collection_prefix: str = Field(default="profile_")

    #: Submitted content lives here until the worker consumes it. Long enough
    #: that a backlog or a paused worker does not destroy user input.
    content_ttl_seconds: int = Field(default=86_400, ge=60)

    def require_music_credentials(self) -> None:
        """Check the selected provider is actually usable.

        A method rather than a boot validator, like `require_projection`:
        a deployment that never enriches music should not be unable to start
        for want of credentials it will never use.
        """
        needs_spotify = self.music_provider in ("combined", "spotify")
        needs_musicbrainz = self.music_provider in ("combined", "musicbrainz")

        if needs_spotify and not (self.spotify_client_id and self.spotify_client_secret):
            raise RuntimeError(
                f"MUSIC_PROVIDER={self.music_provider} needs SPOTIFY_CLIENT_ID "
                f"and SPOTIFY_CLIENT_SECRET. Create an app at "
                f"https://developer.spotify.com/dashboard"
            )

        if needs_musicbrainz and not self.musicbrainz_user_agent:
            raise RuntimeError(
                f"MUSIC_PROVIDER={self.music_provider} needs "
                f"MUSICBRAINZ_USER_AGENT, e.g. 'BlindDate/0.1 "
                f"( you@example.com )'. MusicBrainz blocks requests that do "
                f"not identify the application and a contact."
            )

    @model_validator(mode="after")
    def check_reduction_is_a_reduction(self) -> "Settings":
        if self.match_dim >= self.raw_dim:
            raise ValueError(
                f"MATCH_DIM ({self.match_dim}) must be smaller than RAW_DIM "
                f"({self.raw_dim}); a projection that does not reduce is a "
                f"misconfiguration, not a no-op — it would put raw-width "
                f"vectors into the queue payload (04 §3.5)."
            )
        return self

    def require_projection(self) -> str:
        """Path to the fitted projection, or a clear failure.

        Split out rather than validated unconditionally because encoding and
        reducing are separately useful: a fitting job needs the encoder and no
        projection, which is exactly how the projection gets built.
        """
        if not self.projection_path:
            raise RuntimeError(
                "PROJECTION_PATH is unset. Match vectors cannot be produced "
                "without a fitted projection; run the fitting job first, or "
                "call an encode-only path."
            )
        return self.projection_path


@lru_cache
def get_settings() -> Settings:
    """Cached so the environment is read once per process.

    FastAPI dependencies call this per request; without the cache that would
    re-parse and re-validate the environment on every call.
    """
    return Settings()

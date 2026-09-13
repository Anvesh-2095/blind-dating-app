"""Configuration, validated at boot.

Same posture as the sibling services (matchmaking invariant 16): environment
in, validated once, nothing numeric hardcoded in inference code.
"""

from __future__ import annotations

from functools import lru_cache
from pathlib import Path

from pydantic import Field, field_validator
from pydantic_settings import BaseSettings, SettingsConfigDict

#: Anchored to this file, not the working directory - see the note in the
#: embedding service's config for why a bare ".env" silently loads nothing.
SERVICE_ROOT = Path(__file__).resolve().parent.parent
MODELS_DIR = SERVICE_ROOT / "models"


class Settings(BaseSettings):
    model_config = SettingsConfigDict(
        env_file=SERVICE_ROOT / ".env",
        env_file_encoding="utf-8",
        extra="ignore",
        # Without this, pydantic-settings reserves the `model_` prefix and
        # rejects `model_text` / `model_image` as protected names.
        protected_namespaces=(),
    )

    port: int = Field(default=8100, ge=1, le=65535)
    log_level: str = Field(default="INFO")

    # --- models ---
    #: Local folders populated by scripts/download_models.py. Loading from disk
    #: means startup makes no network calls. A hub id such as
    #: "sentence-transformers/all-MiniLM-L6-v2" still works if set explicitly.
    text_model: str = Field(default=str(MODELS_DIR / "all-MiniLM-L6-v2"))
    #: "clip" loads CLIP through sentence-transformers. "hf_vision" loads any
    #: transformers vision backbone such as DINOv2 (needs torchvision). The two
    #: produce vectors in different spaces: switching invalidates every stored
    #: image embedding, which the embedding service detects by model name.
    image_backend: str = Field(default="clip")
    image_model: str = Field(default=str(MODELS_DIR / "clip-ViT-B-32"))

    #: Which encoders to load at boot. Loading is eager (see registry), so a
    #: deployment that only needs text should not pay CLIP's ~600 MB of
    #: weights and its load time for nothing.
    enabled: list[str] = Field(default=["text", "image"])

    #: "auto" resolves to cuda when available, else cpu. Pinned explicitly in
    #: tests and in CPU-only deployments so a missing GPU is a config decision
    #: rather than a silent 30x slowdown nobody notices.
    device: str = Field(default="auto")

    # --- request shape ---
    #: Upper bound on items per request. Batching is where transformer
    #: throughput comes from, but an unbounded batch is an OOM waiting for the
    #: one caller who sends ten thousand strings.
    max_batch: int = Field(default=256, ge=1)

    #: L2-normalise on the way out. Everything downstream compares with cosine,
    #: and on normalised vectors cosine is just a dot product — so normalising
    #: once here saves every consumer from doing it, and from the bugs where
    #: one consumer forgets.
    normalize: bool = Field(default=True)

    @field_validator("device")
    @classmethod
    def known_device(cls, v: str) -> str:
        allowed = {"auto", "cpu", "cuda"}
        if v not in allowed:
            raise ValueError(f"DEVICE must be one of {sorted(allowed)}, got {v!r}")
        return v

    @field_validator("text_model", "image_model")
    @classmethod
    def local_model_exists(cls, v: str) -> str:
        """Fail at boot, clearly, when a local model folder was never downloaded.

        Without this, a missing folder is handed to sentence-transformers as if
        it were a hub id, and the failure surfaces as a confusing repository
        lookup error from deep inside the library.
        """
        looks_local = Path(v).is_absolute() or v.startswith((".", "models"))
        if looks_local and not Path(v).is_dir():
            raise ValueError(
                f"model folder {v} does not exist - run "
                f"`python scripts/download_models.py` first"
            )
        return v

    @field_validator("image_backend")
    @classmethod
    def known_backend(cls, v: str) -> str:
        allowed = {"hf_vision", "clip"}
        if v not in allowed:
            raise ValueError(f"IMAGE_BACKEND must be one of {sorted(allowed)}, got {v!r}")
        return v

    @field_validator("enabled")
    @classmethod
    def known_encoders(cls, v: list[str]) -> list[str]:
        allowed = {"text", "image"}
        unknown = set(v) - allowed
        if unknown:
            raise ValueError(
                f"ENABLED contains unknown encoders {sorted(unknown)}; "
                f"allowed: {sorted(allowed)}"
            )
        if not v:
            raise ValueError("ENABLED is empty — the service would serve nothing")
        return v

    def resolve_device(self) -> str:
        if self.device != "auto":
            return self.device
        try:
            import torch

            return "cuda" if torch.cuda.is_available() else "cpu"
        except ImportError:
            return "cpu"


@lru_cache
def get_settings() -> Settings:
    return Settings()

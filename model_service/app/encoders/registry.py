"""Holds the loaded encoders for the process lifetime.

Loading is eager, at startup, and the process exits if it fails. A lazily
loaded model turns the first request after every deploy into a multi-second
outlier, and turns a bad model name into a 500 served to a user rather than a
crash the rollout would have caught.
"""

from __future__ import annotations

import logging

from ..config import Settings
from .base import Encoder
from .sentence import ImageEncoder, TextEncoder
from .vision import HFVisionEncoder

logger = logging.getLogger(__name__)


class Registry:
    def __init__(self) -> None:
        self._encoders: dict[str, Encoder] = {}

    def load(self, settings: Settings) -> None:
        device = settings.resolve_device()

        if "text" in settings.enabled:
            self._encoders["text"] = TextEncoder(
                settings.text_model, device, settings.normalize
            )
        if "image" in settings.enabled:
            image_cls = HFVisionEncoder if settings.image_backend == "hf_vision" else ImageEncoder
            self._encoders["image"] = image_cls(
                settings.image_model, device, settings.normalize
            )

        for name, enc in self._encoders.items():
            logger.info(
                "encoder ready: %s model=%s dim=%d device=%s normalized=%s",
                name,
                enc.info.model,
                enc.info.dim,
                enc.info.device,
                enc.info.normalized,
            )

    def get(self, name: str) -> Encoder | None:
        return self._encoders.get(name)

    def names(self) -> list[str]:
        return sorted(self._encoders)

    def all(self) -> list[Encoder]:
        return [self._encoders[n] for n in self.names()]


#: One registry per process, populated by the app's lifespan hook. A module
#: global rather than a FastAPI dependency because the models are genuinely
#: process-wide state — there is exactly one copy of the weights, and pretending
#: otherwise would invite a second load.
registry = Registry()

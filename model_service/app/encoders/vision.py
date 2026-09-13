"""Image encoder backed by a plain transformers vision model.

Exists because the default image model, DINOv2-small, is not loadable as a
SentenceTransformer. It is chosen over CLIP for size: 88 MB of weights against
CLIP ViT-B/32's 605 MB, which is the difference between loading and crashing on
a machine near its memory commit limit.

What changes with the model, and is worth knowing: CLIP's space is aligned with
language, so "beach" photos land near the word "beach". DINOv2 is
self-supervised on images alone and captures visual structure and appearance
more directly. Both give usable similarity; they do not give the *same*
similarity, so vectors from one are not comparable with vectors from the other.
"""

from __future__ import annotations

import logging

from .base import EncoderInfo, model_display_name
from .sentence import ImageEncoder

logger = logging.getLogger(__name__)


class HFVisionEncoder:
    def __init__(self, model_name: str, device: str, normalize: bool) -> None:
        import torch
        from transformers import AutoImageProcessor, AutoModel

        logger.info("loading vision model %s on %s", model_name, device)
        self._torch = torch
        self._processor = AutoImageProcessor.from_pretrained(model_name)
        # low_cpu_mem_usage avoids materialising a randomly-initialised copy of
        # the model before the real weights are loaded into it, which otherwise
        # roughly doubles peak memory during startup.
        self._model = (
            AutoModel.from_pretrained(model_name, low_cpu_mem_usage=True)
            .to(device)
            .eval()
        )
        self._device = device
        self._normalize = normalize
        self._info = EncoderInfo(
            name="image",
            model=model_display_name(model_name),
            dim=self._model.config.hidden_size,
            device=device,
            normalized=normalize,
        )

    @property
    def info(self) -> EncoderInfo:
        return self._info

    def encode(self, items: list[str]) -> list[list[float]]:
        if not items:
            return []

        # Same decoding and validation as the CLIP path, so a malformed upload
        # fails with the same EncoderError (and the same 422) either way.
        images = [ImageEncoder._decode(b64, i) for i, b64 in enumerate(items)]

        torch = self._torch
        with torch.inference_mode():
            inputs = self._processor(images=images, return_tensors="pt").to(self._device)
            out = self._model(**inputs)

            # DINOv2's pooler output is the layer-normed CLS token — the
            # whole-image summary. Models without a pooler fall back to the raw
            # CLS token, which is what the pooler would have normalised.
            pooled = getattr(out, "pooler_output", None)
            feats = pooled if pooled is not None else out.last_hidden_state[:, 0]

            if self._normalize:
                feats = torch.nn.functional.normalize(feats, dim=-1)

        return feats.cpu().tolist()

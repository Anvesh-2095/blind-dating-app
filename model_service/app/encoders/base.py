"""The encoder abstraction.

A Protocol rather than an ABC: implementations are structurally typed, so a
test double needs only the right shape, not an inheritance relationship. That
matters because the real implementations each drag a few hundred megabytes of
weights behind them, and no unit test should have to load one.
"""

from __future__ import annotations

from dataclasses import dataclass
from typing import Protocol, runtime_checkable


@dataclass(frozen=True)
class EncoderInfo:
    """What an encoder is and what it emits.

    `dim` is served over the API on purpose. The embedding service carries its
    own `raw_dim` setting, and a mismatch between the two produces vectors of
    the wrong width that are perfectly valid JSON — the kind of failure that
    surfaces much later as bad match quality rather than as an error. Exposing
    the true width makes the mismatch checkable at startup.
    """

    name: str
    model: str
    dim: int
    device: str
    normalized: bool


def model_display_name(model: str) -> str:
    """A stable identity for a model, independent of where it lives on disk.

    Encoders report this as `EncoderInfo.model`, and the embedding service
    stores it next to every vector as provenance. A local folder path would make
    that identity machine-specific: moving the service to another directory or
    host would change the string, and every stored vector would falsely appear
    to come from a different model. The folder name is what stays constant.
    """
    from pathlib import Path

    p = Path(model)
    return p.name if p.is_dir() else model


@runtime_checkable
class Encoder(Protocol):
    """Turns a batch of inputs into a batch of vectors.

    Batch in, batch out, always — never a single-item method. Transformer
    throughput comes almost entirely from batching, and an API shaped around
    one item at a time invites callers to loop, which is where the performance
    goes. A caller with one item passes a list of one.
    """

    @property
    def info(self) -> EncoderInfo: ...

    def encode(self, items: list) -> list[list[float]]: ...


class EncoderError(RuntimeError):
    """Raised when encoding fails for a reason the caller can act on.

    Distinct from an unexpected exception: a malformed image is the caller's
    problem and maps to a 4xx, while a CUDA OOM is ours and maps to a 5xx.
    Collapsing both into one type would make that distinction unavailable at
    the HTTP boundary.
    """

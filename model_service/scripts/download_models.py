"""Download the encoders into model_service/models/ so the service runs offline.

    python scripts/download_models.py

Loading from a local folder rather than the HuggingFace cache means startup
makes no network calls at all — no hub HEAD requests that hang on a flaky
connection, and no surprise re-download when the cache is cleared. Re-running
is safe: files already present are skipped.
"""

from __future__ import annotations

import os
import sys
from pathlib import Path

# Plain HTTP instead of the Rust xet downloader, which failed a 2 MB allocation
# and aborted the process on this machine when memory was tight.
os.environ.setdefault("HF_HUB_DISABLE_XET", "1")

from huggingface_hub import HfApi, snapshot_download  # noqa: E402

ROOT = Path(__file__).resolve().parent.parent
MODELS_DIR = ROOT / "models"

MODELS = {
    "all-MiniLM-L6-v2": "sentence-transformers/all-MiniLM-L6-v2",
    "clip-ViT-B-32": "sentence-transformers/clip-ViT-B-32",
}

#: Export formats sentence-transformers never reads. Several of these repos ship
#: ONNX, OpenVINO, TensorFlow and Flax copies of the same weights, which would
#: multiply the download for nothing.
ALWAYS_SKIP = [
    "*.onnx",
    "onnx/*",
    "openvino/*",
    "*.h5",
    "*.msgpack",
    "tf_model*",
    "flax_model*",
    "rust_model*",
    "*.ot",
]


def skip_patterns(repo_id: str) -> list[str]:
    """Skip PyTorch .bin files when safetensors of the same weights exist."""
    files = HfApi().list_repo_files(repo_id)
    patterns = list(ALWAYS_SKIP)
    if any(f.endswith(".safetensors") for f in files):
        patterns.append("*.bin")
    return patterns


def folder_mb(path: Path) -> float:
    return sum(f.stat().st_size for f in path.rglob("*") if f.is_file()) / 1e6


def main() -> int:
    MODELS_DIR.mkdir(exist_ok=True)

    for name, repo_id in MODELS.items():
        dest = MODELS_DIR / name
        print(f"\n{repo_id} -> {dest}")
        try:
            snapshot_download(
                repo_id,
                local_dir=dest,
                ignore_patterns=skip_patterns(repo_id),
            )
        except Exception as exc:
            print(f"  FAILED: {type(exc).__name__}: {exc}")
            print("  Re-run the script; completed files are kept and skipped.")
            return 1
        print(f"  done, {folder_mb(dest):.1f} MB")

    return 0


if __name__ == "__main__":
    sys.exit(main())

"""Check a running model_service end to end.

    python scripts/smoke_test.py
    python scripts/smoke_test.py http://localhost:8100

Verifies more than "it responds": widths match what the models report, vectors
are unit length, and the text space actually encodes meaning — a model that
loaded the wrong weights or silently fell back to something random would pass
a status check and fail the similarity check.
"""

from __future__ import annotations

import base64
import io
import math
import sys

import httpx
from PIL import Image

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://localhost:8100"


def cosine(a: list[float], b: list[float]) -> float:
    dot = sum(x * y for x, y in zip(a, b))
    return dot / (math.sqrt(sum(x * x for x in a)) * math.sqrt(sum(y * y for y in b)))


def png_b64(color: tuple[int, int, int]) -> str:
    buf = io.BytesIO()
    Image.new("RGB", (224, 224), color).save(buf, format="PNG")
    return base64.b64encode(buf.getvalue()).decode("ascii")


def check(label: str, ok: bool, detail: str = "") -> bool:
    print(f"  [{'PASS' if ok else 'FAIL'}] {label}" + (f"  ({detail})" if detail else ""))
    return ok


def main() -> int:
    results: list[bool] = []

    with httpx.Client(timeout=120) as c:
        models = {m["name"]: m for m in c.get(f"{BASE}/v1/models").json()["models"]}
        print("loaded models:")
        for name, m in models.items():
            print(f"  {name:6} {m['model']:24} {m['dim']}-d on {m['device']}")
        results.append(check("text and image both loaded", {"text", "image"} <= set(models)))

        # --- text ---
        sentences = [
            "I love hiking in the mountains on weekends.",
            "Spending Saturdays trekking up hills is my favourite thing.",
            "The quarterly tax filing deadline is next Tuesday.",
        ]
        body = c.post(f"{BASE}/v1/embed/text", json={"inputs": sentences}).json()
        vecs = body["vectors"]
        print("\ntext:")
        results.append(check("one vector per input", len(vecs) == 3))
        results.append(check(
            "width matches /v1/models",
            all(len(v) == models["text"]["dim"] for v in vecs),
            f"{len(vecs[0])}-d",
        ))
        results.append(check(
            "unit length",
            all(abs(math.sqrt(sum(x * x for x in v)) - 1) < 1e-3 for v in vecs),
        ))
        similar, unrelated = cosine(vecs[0], vecs[1]), cosine(vecs[0], vecs[2])
        results.append(check(
            "paraphrase closer than unrelated sentence",
            similar > unrelated,
            f"hiking~trekking {similar:.3f} vs hiking~taxes {unrelated:.3f}",
        ))

        # --- image ---
        images = [png_b64((210, 40, 40)), png_b64((200, 45, 45)), png_b64((30, 60, 220))]
        body = c.post(f"{BASE}/v1/embed/image", json={"inputs": images}).json()
        ivecs = body["vectors"]
        print("\nimage:")
        results.append(check("one vector per input", len(ivecs) == 3))
        results.append(check(
            "width matches /v1/models",
            all(len(v) == models["image"]["dim"] for v in ivecs),
            f"{len(ivecs[0])}-d",
        ))
        results.append(check(
            "unit length",
            all(abs(math.sqrt(sum(x * x for x in v)) - 1) < 1e-3 for v in ivecs),
        ))
        near, far = cosine(ivecs[0], ivecs[1]), cosine(ivecs[0], ivecs[2])
        results.append(check(
            "near-identical colours closer than different colours",
            near > far,
            f"red~red {near:.3f} vs red~blue {far:.3f}",
        ))

        # --- bad input is the caller's fault, not a crash ---
        resp = c.post(f"{BASE}/v1/embed/image", json={"inputs": ["not-an-image"]})
        print("\nerrors:")
        results.append(check("malformed image -> 422", resp.status_code == 422, str(resp.status_code)))

    passed = sum(results)
    print(f"\n{passed}/{len(results)} checks passed")
    return 0 if passed == len(results) else 1


if __name__ == "__main__":
    sys.exit(main())

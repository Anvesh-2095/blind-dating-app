"""Entry point. Construction and wiring only.

Models load in the lifespan hook so the process is either serving with weights
resident or not serving at all — there is no state where it accepts traffic and
loads on demand.
"""

from __future__ import annotations

import os

# Must run before numpy or torch is imported anywhere in the process.
#
# OpenBLAS, OpenMP and MKL each pre-allocate a working buffer per thread at
# import time, defaulting to one thread per logical core. On a many-core machine
# near its memory commit limit, those buffers alone fail to allocate and the
# process dies with "OpenBLAS error: Memory allocation still failed" before a
# single model has loaded. Batched inference on a few hundred profile items
# gains little from more threads than this, and the limit is still overridable
# from the environment.
for _var in ("OPENBLAS_NUM_THREADS", "OMP_NUM_THREADS", "MKL_NUM_THREADS"):
    os.environ.setdefault(_var, "2")

import logging  # noqa: E402
from contextlib import asynccontextmanager  # noqa: E402

from fastapi import FastAPI

from app.api.routes import router
from app.config import Settings, get_settings
from app.encoders.registry import registry

logger = logging.getLogger(__name__)


def create_app(settings: Settings | None = None) -> FastAPI:
    settings = settings or get_settings()

    logging.basicConfig(
        level=settings.log_level.upper(),
        format="%(asctime)s %(levelname)s %(name)s %(message)s",
    )

    @asynccontextmanager
    async def lifespan(_: FastAPI):
        # Failing here takes the process down, which is the point: a rollout
        # should not complete if the weights cannot load.
        registry.load(settings)
        yield
        logger.info("shutting down")

    app = FastAPI(
        title="Model Service",
        description=(
            "Serves MiniLM (text) and CLIP (image) embeddings. Pure inference: "
            "no storage, no network egress, no knowledge of trait categories."
        ),
        version="0.1.0",
        lifespan=lifespan,
    )
    app.include_router(router)
    return app


app = create_app()


if __name__ == "__main__":
    import uvicorn

    # reload=False unlike the embedding service: a reloader would re-import the
    # module and load several hundred megabytes of weights on every file save.
    uvicorn.run(app, host="0.0.0.0", port=get_settings().port)

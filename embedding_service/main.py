"""Entry point. Construction and wiring only — no logic.

An app factory rather than a module-level `app` so tests can construct an
instance with their own settings instead of inheriting the process environment.
"""

from __future__ import annotations

import logging
from contextlib import asynccontextmanager

from fastapi import FastAPI

from app.api.deps import Runtime
from app.api.routes import router
from app.config import Settings, get_settings


def create_app(settings: Settings | None = None) -> FastAPI:
    settings = settings or get_settings()

    logging.basicConfig(
        level=settings.log_level.upper(),
        format="%(asctime)s %(levelname)s %(name)s %(message)s",
    )

    @asynccontextmanager
    async def lifespan(app: FastAPI):
        # Constructed here but not connected: see app/api/deps.py for why the
        # dependencies are built on first request rather than at boot.
        app.state.runtime = Runtime(settings)
        yield
        await app.state.runtime.close()

    app = FastAPI(
        title="Embedding Service",
        description=(
            "Enriches profile content with music and film metadata, embeds text "
            "and images via model_service, and stores the concatenated vector "
            "in Postgres."
        ),
        version="0.2.0",
        lifespan=lifespan,
    )
    app.include_router(router)
    return app


app = create_app()


if __name__ == "__main__":
    import uvicorn

    uvicorn.run("main:app", host="0.0.0.0", port=get_settings().port, reload=True)

"""Image fetcher tests. The SSRF guard is the point of most of these."""

from __future__ import annotations

import asyncio
import base64

import httpx
import pytest

from app.embeddings.images import ImageFetcher, ImageFetchError

ALLOWED = {"cdn.blinddate.app"}


def fetcher(handler, **kwargs) -> ImageFetcher:
    client = httpx.AsyncClient(
        transport=httpx.MockTransport(handler), follow_redirects=False
    )
    return ImageFetcher(ALLOWED, client=client, **kwargs)


def ok(req):
    return httpx.Response(200, content=b"\x89PNGfake-bytes")


def run(coro):
    return asyncio.run(coro)


@pytest.mark.parametrize(
    "location",
    [
        "s3://bucket/photo.jpg",
        "file:///etc/passwd",
        "ftp://cdn.blinddate.app/a.jpg",
        "gopher://cdn.blinddate.app/",
    ],
)
def test_non_http_schemes_are_rejected(location):
    with pytest.raises(ImageFetchError):
        fetcher(ok).check(location)


@pytest.mark.parametrize(
    "location",
    [
        "http://169.254.169.254/latest/meta-data/",  # cloud metadata
        "http://localhost:5432/",
        "http://10.0.0.5/internal.jpg",
        "https://evil.example.com/a.jpg",
        "https://cdn.blinddate.app.evil.com/a.jpg",  # suffix trick
    ],
)
def test_hosts_outside_the_allowlist_are_rejected(location):
    with pytest.raises(ImageFetchError):
        fetcher(ok).check(location)


def test_empty_allowlist_fails_closed():
    f = ImageFetcher(set(), client=httpx.AsyncClient(transport=httpx.MockTransport(ok)))
    with pytest.raises(ImageFetchError, match="IMAGE_ALLOWED_HOSTS is empty"):
        f.check("https://cdn.blinddate.app/a.jpg")


def test_allowed_host_returns_base64_bytes():
    b64 = run(fetcher(ok).fetch_b64("https://cdn.blinddate.app/a.jpg"))
    assert base64.b64decode(b64) == b"\x89PNGfake-bytes"


def test_redirect_is_not_followed():
    """An allowed host that 302s to an internal address must not be chased."""

    def redirect(req):
        return httpx.Response(
            302, headers={"Location": "http://169.254.169.254/latest/meta-data/"}
        )

    with pytest.raises(ImageFetchError, match="302"):
        run(fetcher(redirect).fetch_b64("https://cdn.blinddate.app/a.jpg"))


def test_oversize_body_is_rejected_without_trusting_content_length():
    def huge(req):
        return httpx.Response(200, content=b"x" * 5000)

    with pytest.raises(ImageFetchError, match="limit"):
        run(fetcher(huge, max_bytes=1000).fetch_b64("https://cdn.blinddate.app/a.jpg"))


def test_non_200_is_an_error():
    def missing(req):
        return httpx.Response(404)

    with pytest.raises(ImageFetchError, match="404"):
        run(fetcher(missing).fetch_b64("https://cdn.blinddate.app/a.jpg"))

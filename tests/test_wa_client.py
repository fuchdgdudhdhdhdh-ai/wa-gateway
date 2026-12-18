import asyncio

import httpx
import pytest

from bot.wa_client import WAClient, WAClientError


class FakeResponse:
    def __init__(self, status_code=200, payload=None, text=""):
        self.status_code = status_code
        self.payload = payload
        self.text = text
        self.is_error = status_code >= 400

    def json(self):
        if self.payload is ...:
            raise ValueError("invalid json")
        return self.payload


class FakeAsyncClient:
    response = None
    error = None

    def __init__(self, *args, **kwargs):
        pass

    async def __aenter__(self):
        return self

    async def __aexit__(self, *args):
        return False

    async def request(self, *args, **kwargs):
        if self.error:
            raise self.error
        return self.response


def test_sidecar_429_preserves_retry_after(monkeypatch):
    FakeAsyncClient.response = FakeResponse(
        429,
        {"error": "temporarily_unavailable (retry_after=90)", "retry_after": 90},
    )
    FakeAsyncClient.error = None
    monkeypatch.setattr(httpx, "AsyncClient", FakeAsyncClient)
    client = WAClient()
    with pytest.raises(WAClientError) as caught:
        asyncio.run(client.request_code(123, "15551234567", "sms"))
    assert caught.value.status_code == 429
    assert caught.value.retry_after == 90


def test_sidecar_rejects_non_object_json(monkeypatch):
    FakeAsyncClient.response = FakeResponse(200, ["unexpected"])
    FakeAsyncClient.error = None
    monkeypatch.setattr(httpx, "AsyncClient", FakeAsyncClient)
    with pytest.raises(WAClientError, match="неожиданного формата"):
        asyncio.run(WAClient().status(123))


def test_sidecar_rejects_invalid_json(monkeypatch):
    FakeAsyncClient.response = FakeResponse(200, ..., "not json")
    FakeAsyncClient.error = None
    monkeypatch.setattr(httpx, "AsyncClient", FakeAsyncClient)
    with pytest.raises(WAClientError, match="некорректный JSON"):
        asyncio.run(WAClient().status(123))


def test_sidecar_timeout_becomes_actionable_error(monkeypatch):
    FakeAsyncClient.error = httpx.ReadTimeout("late")
    monkeypatch.setattr(httpx, "AsyncClient", FakeAsyncClient)
    with pytest.raises(WAClientError, match="тайм-аут"):
        asyncio.run(WAClient().status(123))
    FakeAsyncClient.error = None

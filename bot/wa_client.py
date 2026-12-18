from __future__ import annotations

import httpx

from bot.config import config


class WAClientError(RuntimeError):
    def __init__(
        self,
        message: str,
        status_code: int | None = None,
        retry_after: int | None = None,
    ):
        super().__init__(message)
        self.status_code = status_code
        self.retry_after = retry_after


class WAClient:
    def __init__(self):
        self.base_url = config.wa_url.rstrip("/")
        self.headers = {"X-Internal-Secret": config.internal_secret}
        self.timeout = httpx.Timeout(90.0, connect=5.0)

    async def _request(self, method: str, path: str, **kwargs) -> dict:
        if not self.base_url:
            raise WAClientError("WhatsApp sidecar URL is not configured")
        try:
            async with httpx.AsyncClient(timeout=self.timeout) as client:
                response = await client.request(
                    method,
                    f"{self.base_url}{path}",
                    headers=self.headers,
                    **kwargs,
                )
        except httpx.TimeoutException as exc:
            raise WAClientError("тайм-аут соединения с WhatsApp sidecar") from exc
        except httpx.HTTPError as exc:
            raise WAClientError("сервис WhatsApp sidecar недоступен") from exc

        try:
            data = response.json()
        except ValueError as exc:
            detail = response.text[:300].strip()
            if response.is_error:
                raise WAClientError(
                    detail or f"sidecar HTTP {response.status_code}",
                    status_code=response.status_code,
                ) from exc
            raise WAClientError("sidecar вернул некорректный JSON", status_code=response.status_code) from exc

        if not isinstance(data, dict):
            raise WAClientError("sidecar вернул ответ неожиданного формата", status_code=response.status_code)

        if response.is_error:
            error = data.get("error") or data.get("message") or f"sidecar HTTP {response.status_code}"
            retry_after = data.get("retry_after")
            try:
                retry_after = int(retry_after) if retry_after is not None else None
            except (TypeError, ValueError):
                retry_after = None
            raise WAClientError(str(error), response.status_code, retry_after)

        return data

    async def request_code(self, telegram_id: int, phone: str, method: str) -> dict:
        return await self._request(
            "POST",
            "/api/request-code",
            json={"telegram_id": telegram_id, "phone": phone, "method": method},
        )

    async def register(self, telegram_id: int, phone: str, code: str, name: str = "User") -> dict:
        return await self._request(
            "POST",
            "/api/register",
            json={"telegram_id": telegram_id, "phone": phone, "code": code, "name": name},
        )

    async def set_name(self, telegram_id: int, name: str) -> dict:
        return await self._request(
            "POST",
            "/api/set-name",
            json={"telegram_id": telegram_id, "name": name},
        )

    async def approve_link(self, telegram_id: int, code: str) -> dict:
        return await self._request(
            "POST",
            "/api/approve-link",
            json={"telegram_id": telegram_id, "code": code},
        )

    async def logout(self, telegram_id: int) -> dict:
        return await self._request(
            "POST",
            "/api/logout",
            json={"telegram_id": telegram_id},
        )

    async def status(self, telegram_id: int) -> dict:
        return await self._request("GET", f"/api/status/{telegram_id}")

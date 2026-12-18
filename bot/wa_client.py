import httpx
from bot.config import config


class WAClientError(RuntimeError):
    pass


class WAClient:
    def __init__(self):
        self.base_url = config.wa_url.rstrip("/")
        self.headers = {"X-Internal-Secret": config.internal_secret}

    async def _request(self, method: str, path: str, **kwargs):
        try:
            async with httpx.AsyncClient(timeout=90) as client:
                response = await client.request(
                    method, self.base_url + path, headers=self.headers, **kwargs
                )
        except httpx.HTTPError as exc:
            raise WAClientError(f"WhatsApp sidecar unavailable: {exc}") from exc

        try:
            data = response.json()
        except ValueError:
            data = {"error": response.text or f"sidecar HTTP {response.status_code}"}

        if response.is_error:
            error = data.get("error") if isinstance(data, dict) else None
            raise WAClientError(str(error or f"sidecar HTTP {response.status_code}"))
        if not isinstance(data, dict):
            raise WAClientError("invalid response from WhatsApp sidecar")
        return data

    async def request_code(self, telegram_id, phone, method):
        return await self._request(
            "POST",
            "/api/request-code",
            json={"telegram_id": telegram_id, "phone": phone, "method": method},
        )

    async def register(self, telegram_id, phone, code, name="User"):
        return await self._request(
            "POST",
            "/api/register",
            json={"telegram_id": telegram_id, "phone": phone, "code": code, "name": name},
        )

    async def set_name(self, telegram_id, name):
        return await self._request(
            "POST", "/api/set-name", json={"telegram_id": telegram_id, "name": name}
        )

    async def approve_link(self, telegram_id, code):
        return await self._request(
            "POST", "/api/approve-link", json={"telegram_id": telegram_id, "code": code}
        )

    async def logout(self, telegram_id):
        return await self._request(
            "POST", "/api/logout", json={"telegram_id": telegram_id}
        )

    async def status(self, telegram_id):
        return await self._request("GET", f"/api/status/{telegram_id}")

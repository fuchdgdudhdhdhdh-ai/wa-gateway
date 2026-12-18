import asyncio
import os
import subprocess
from contextlib import asynccontextmanager

from aiogram import Bot, Dispatcher
from aiogram.fsm.storage.memory import MemoryStorage
from fastapi import FastAPI, Header, HTTPException, Request
from fastapi.responses import JSONResponse
import httpx

from bot.config import config
from bot.handlers import router, set_dependencies
from bot.repo import Repository

repository = None
telegram_bot = None
dispatcher = Dispatcher(storage=MemoryStorage())
sidecar_process = None


def internal_auth(value: str | None):
    if not config.internal_secret or value != config.internal_secret:
        raise HTTPException(status_code=401, detail="unauthorized")


async def start_sidecar():
    global sidecar_process
    await asyncio.sleep(1)
    sidecar_path = os.getenv("WA_SIDECAR_BINARY", "./wa-sidecar")
    if not os.path.isfile(sidecar_path):
        raise RuntimeError(f"WhatsApp sidecar binary not found: {sidecar_path}")
    env = os.environ.copy()
    port = os.getenv("PORT", "8000")
    env["PYTHON_INTERNAL_URL"] = f"http://127.0.0.1:{port}"
    sidecar_process = subprocess.Popen([sidecar_path], env=env)


@asynccontextmanager
async def lifespan(app: FastAPI):
    global repository, telegram_bot
    if not config.bot_token:
        raise RuntimeError("BOT_TOKEN is required")
    if not config.internal_secret:
        raise RuntimeError("INTERNAL_SECRET is required")
    repository = await Repository.connect(config.database_url)
    telegram_bot = Bot(config.bot_token)
    dispatcher.include_router(router)
    set_dependencies(repository)
    webhook_url = config.webhook_url or os.getenv("RENDER_EXTERNAL_URL", "")
    if webhook_url:
        await telegram_bot.set_webhook(
            webhook_url.rstrip("/") + "/telegram/webhook",
            secret_token=config.webhook_secret or None,
        )
    try:
        # Start the sidecar as part of application startup. Its Go entrypoint
        # waits briefly before issuing callbacks, allowing Uvicorn to bind first.
        await start_sidecar()
        yield
    finally:
        if sidecar_process and sidecar_process.poll() is None:
            sidecar_process.terminate()
            try:
                sidecar_process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                sidecar_process.kill()
                sidecar_process.wait(timeout=5)
        if telegram_bot:
            await telegram_bot.session.close()
        if repository:
            await repository.close()


app = FastAPI(title="wa-gateway", lifespan=lifespan)


@app.get("/healthz")
async def healthz():
    if repository is None:
        return JSONResponse({"status": "starting"}, status_code=503)
    try:
        async with repository.pool.acquire(timeout=1.5) as conn:
            await asyncio.wait_for(conn.fetchval("SELECT 1"), timeout=1.5)
    except Exception:
        return JSONResponse({"status": "unhealthy"}, status_code=503)
    if sidecar_process is None or sidecar_process.poll() is not None:
        return JSONResponse({"status": "sidecar_unavailable"}, status_code=503)
    try:
        async with httpx.AsyncClient(timeout=2) as client:
            response = await client.get(config.wa_url.rstrip("/") + "/healthz")
            response.raise_for_status()
    except Exception:
        return JSONResponse({"status": "sidecar_not_ready"}, status_code=503)
    return {"status": "ok"}


@app.post("/telegram/webhook")
async def telegram_webhook(request: Request, x_telegram_bot_api_secret_token: str | None = Header(default=None)):
    if config.webhook_secret and x_telegram_bot_api_secret_token != config.webhook_secret:
        raise HTTPException(status_code=401, detail="invalid webhook secret")
    if telegram_bot is None:
        raise HTTPException(status_code=503, detail="bot is starting")
    await dispatcher.feed_raw_update(telegram_bot, await request.json())
    return {"ok": True}


@app.post("/internal/link-request")
async def internal_link_request(request: Request, x_internal_secret: str | None = Header(default=None)):
    internal_auth(x_internal_secret)
    payload = await request.json()
    telegram_id = int(payload["telegram_id"])
    if telegram_id <= 0 or not await repository.get_user(telegram_id):
        raise HTTPException(status_code=404, detail="user session not found")
    platform = payload.get("platform") or "браузер"
    await telegram_bot.send_message(
        telegram_id,
        f"Запрос на привязку от {platform}. Отправь 8-символьный код из WhatsApp Web.",
    )
    from bot.handlers import link_waiting
    link_waiting.add(telegram_id)
    return {"ok": True}


@app.post("/internal/link-success")
async def internal_link_success(request: Request, x_internal_secret: str | None = Header(default=None)):
    internal_auth(x_internal_secret)
    payload = await request.json()
    telegram_id = int(payload["telegram_id"])
    from bot.handlers import link_waiting
    link_waiting.discard(telegram_id)
    await telegram_bot.send_message(telegram_id, "Готово. Браузер привязан.")
    return {"ok": True}


@app.post("/internal/status")
async def internal_status(request: Request, x_internal_secret: str | None = Header(default=None)):
    internal_auth(x_internal_secret)
    payload = await request.json()
    if payload.get("event") == "restore":
        telegram_id = await repository.find_telegram_by_device(payload["device_id"])
        return {"telegram_id": telegram_id or 0}
    telegram_id = int(payload.get("telegram_id") or 0)
    device_id = payload.get("device_id")
    if payload.get("event") == "registered":
        await repository.upsert_user(
            telegram_id, payload.get("phone", ""), device_id, payload.get("push_name", "User")
        )
    elif telegram_id and payload.get("status") == "logged_out":
        await repository.delete_user(telegram_id)
        from bot.handlers import link_waiting
        link_waiting.discard(telegram_id)
        await telegram_bot.send_message(
            telegram_id,
            "WhatsApp-сессия была отключена. Чтобы подключить номер заново, отправь /start.",
        )
    elif telegram_id and device_id:
        await repository.set_device_id(telegram_id, device_id)
    return {"ok": True}

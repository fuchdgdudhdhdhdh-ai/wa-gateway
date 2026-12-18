import asyncio
import hmac
from collections import OrderedDict
import logging
import os
import subprocess
from contextlib import asynccontextmanager

from aiogram import Bot, Dispatcher
from aiogram.exceptions import TelegramAPIError
from aiogram.fsm.storage.memory import MemoryStorage
from fastapi import FastAPI, Header, HTTPException, Request
from fastapi.responses import JSONResponse
import httpx

from bot.config import config
from bot.handlers import link_waiting, router, set_dependencies
from bot.repo import Repository

logger = logging.getLogger(__name__)

repository = None
telegram_bot = None
dispatcher = Dispatcher(storage=MemoryStorage())
sidecar_process = None
update_tasks: set[asyncio.Task] = set()
# Telegram retries the same update when a webhook response is lost. Keep a
# bounded in-memory dedupe window so callbacks/messages are not applied twice.
_seen_update_ids: OrderedDict[int, None] = OrderedDict()
_MAX_SEEN_UPDATES = 10000
# telegram_id -> [lock, users of the lock]; keeps updates of one user in order.
_user_locks: dict[int, list] = {}


def internal_auth(value: str | None):
    if not config.internal_secret or not value:
        raise HTTPException(status_code=401, detail="unauthorized")
    if not hmac.compare_digest(value.encode(), config.internal_secret.encode()):
        raise HTTPException(status_code=401, detail="unauthorized")


def require_ready():
    if repository is None or telegram_bot is None:
        raise HTTPException(status_code=503, detail="service is starting")


async def read_json(request: Request) -> dict:
    try:
        payload = await request.json()
    except ValueError:
        raise HTTPException(status_code=400, detail="invalid json")
    if not isinstance(payload, dict):
        raise HTTPException(status_code=400, detail="invalid payload")
    return payload


def parse_int(value, field: str) -> int:
    if isinstance(value, bool):
        raise HTTPException(status_code=400, detail=f"invalid {field}")
    try:
        return int(value)
    except (TypeError, ValueError):
        raise HTTPException(status_code=400, detail=f"invalid {field}")


async def safe_send(telegram_id: int, text: str):
    try:
        await telegram_bot.send_message(telegram_id, text)
    except TelegramAPIError:
        # e.g. the user blocked the bot; this must not fail the sidecar callback.
        logger.warning("failed to send telegram message to %s", telegram_id, exc_info=True)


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


def update_user_id(data: dict) -> int | None:
    for key in ("message", "edited_message", "callback_query"):
        obj = data.get(key)
        if isinstance(obj, dict):
            user = obj.get("from")
            if isinstance(user, dict) and isinstance(user.get("id"), int):
                return user["id"]
    return None


async def process_update(data: dict) -> bool:
    try:
        uid = update_user_id(data)
        if uid is None:
            await dispatcher.feed_raw_update(telegram_bot, data)
            return True
        entry = _user_locks.setdefault(uid, [asyncio.Lock(), 0])
        entry[1] += 1
        try:
            async with entry[0]:
                await dispatcher.feed_raw_update(telegram_bot, data)
        finally:
            entry[1] -= 1
            if entry[1] == 0:
                _user_locks.pop(uid, None)
        return True
    except asyncio.CancelledError:
        raise
    except Exception:
        logger.exception("failed to process telegram update")
        return False


async def process_update_with_retry(data: dict, update_id: int | None):
    succeeded = await process_update(data)
    if not succeeded and update_id is not None:
        _seen_update_ids.pop(update_id, None)


@asynccontextmanager
async def lifespan(app: FastAPI):
    global repository, telegram_bot
    if not config.bot_token:
        raise RuntimeError("BOT_TOKEN is required")
    if not config.internal_secret:
        raise RuntimeError("INTERNAL_SECRET is required")
    repository = await Repository.connect(config.database_url)
    try:
        telegram_bot = Bot(config.bot_token)
        if router.parent_router is None:
            dispatcher.include_router(router)
        set_dependencies(repository)
        webhook_url = config.webhook_url or os.getenv("RENDER_EXTERNAL_URL", "")
        if webhook_url:
            if not config.webhook_secret:
                raise RuntimeError("WEBHOOK_SECRET is required when the webhook is enabled")
            await telegram_bot.set_webhook(
                webhook_url.rstrip("/") + "/telegram/webhook",
                secret_token=config.webhook_secret,
            )
        # Start the sidecar as part of application startup. Its Go entrypoint
        # waits briefly before issuing callbacks, allowing Uvicorn to bind first.
        await start_sidecar()
        yield
    finally:
        for task in list(update_tasks):
            task.cancel()
        if update_tasks:
            await asyncio.gather(*update_tasks, return_exceptions=True)
        if sidecar_process and sidecar_process.poll() is None:
            sidecar_process.terminate()
            try:
                sidecar_process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                sidecar_process.kill()
                sidecar_process.wait(timeout=5)
        if telegram_bot:
            await telegram_bot.session.close()
            telegram_bot = None
        if repository:
            await repository.close()
            repository = None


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
    if not config.webhook_secret:
        raise HTTPException(status_code=503, detail="webhook secret is not configured")
    if not hmac.compare_digest(
        (x_telegram_bot_api_secret_token or "").encode(), config.webhook_secret.encode()
    ):
        raise HTTPException(status_code=401, detail="invalid webhook secret")
    if telegram_bot is None:
        raise HTTPException(status_code=503, detail="bot is starting")
    data = await read_json(request)
    update_id = data.get("update_id")
    if isinstance(update_id, int) and not isinstance(update_id, bool):
        if update_id in _seen_update_ids:
            return {"ok": True, "duplicate": True}
        _seen_update_ids[update_id] = None
        _seen_update_ids.move_to_end(update_id)
        while len(_seen_update_ids) > _MAX_SEEN_UPDATES:
            _seen_update_ids.popitem(last=False)
    # Answer Telegram immediately: handlers may wait up to 90s for the sidecar,
    # and a slow webhook response makes Telegram re-deliver the same update.
    task = asyncio.create_task(process_update_with_retry(data, update_id if isinstance(update_id, int) and not isinstance(update_id, bool) else None))
    update_tasks.add(task)
    task.add_done_callback(update_tasks.discard)
    return {"ok": True}


@app.post("/internal/link-request")
async def internal_link_request(request: Request, x_internal_secret: str | None = Header(default=None)):
    internal_auth(x_internal_secret)
    require_ready()
    payload = await read_json(request)
    telegram_id = parse_int(payload.get("telegram_id"), "telegram_id")
    if telegram_id <= 0:
        raise HTTPException(status_code=400, detail="invalid telegram_id")
    if not await repository.get_user(telegram_id):
        raise HTTPException(status_code=404, detail="user session not found")
    platform = payload.get("platform") or "браузер"
    await safe_send(
        telegram_id,
        f"Запрос на привязку от {platform}. Отправь 8-символьный код из WhatsApp Web.",
    )
    link_waiting.add(telegram_id)
    return {"ok": True}


@app.post("/internal/link-success")
async def internal_link_success(request: Request, x_internal_secret: str | None = Header(default=None)):
    internal_auth(x_internal_secret)
    require_ready()
    payload = await read_json(request)
    telegram_id = parse_int(payload.get("telegram_id"), "telegram_id")
    if telegram_id <= 0:
        raise HTTPException(status_code=400, detail="invalid telegram_id")
    link_waiting.discard(telegram_id)
    await safe_send(telegram_id, "Готово. Браузер привязан.")
    return {"ok": True}


@app.post("/internal/status")
async def internal_status(request: Request, x_internal_secret: str | None = Header(default=None)):
    internal_auth(x_internal_secret)
    require_ready()
    payload = await read_json(request)
    event = payload.get("event")
    if event == "restore":
        device_id = payload.get("device_id")
        if not isinstance(device_id, str) or not device_id.strip():
            raise HTTPException(status_code=400, detail="device_id is required")
        user = await repository.get_user_by_device(device_id)
        if not user:
            return {"telegram_id": 0}
        return {
            "telegram_id": user["telegram_id"],
            "phone": user["phone"],
            "push_name": user.get("push_name") or "User",
        }

    telegram_id = parse_int(payload.get("telegram_id") or 0, "telegram_id")
    device_id = payload.get("device_id")
    if event == "registered":
        phone = payload.get("phone")
        push_name = payload.get("push_name") or "User"
        if not isinstance(push_name, str) or not (2 <= len(push_name.strip()) <= 25):
            raise HTTPException(status_code=400, detail="invalid push_name")
        if telegram_id <= 0 or not isinstance(phone, str) or not phone.isascii() or not phone.isdigit() or not (8 <= len(phone) <= 15):
            raise HTTPException(status_code=400, detail="invalid registration callback")
        if not isinstance(device_id, str) or not device_id.strip():
            raise HTTPException(status_code=400, detail="invalid device_id")
        await repository.upsert_user(telegram_id, phone, device_id, push_name)
    elif telegram_id and payload.get("status") == "logged_out":
        await repository.delete_user(telegram_id)
        link_waiting.discard(telegram_id)
        await safe_send(
            telegram_id,
            "WhatsApp-сессия была отключена. Чтобы подключить номер заново, отправь /start.",
        )
    elif telegram_id and isinstance(device_id, str) and device_id:
        await repository.set_device_id(telegram_id, device_id)
    elif event not in (None, "restore"):
        raise HTTPException(status_code=400, detail="unsupported status event")
    return {"ok": True}

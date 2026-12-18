from collections import defaultdict, deque
from datetime import datetime, timezone
import re
import time

from aiogram import F, Router
from aiogram.exceptions import TelegramAPIError
from aiogram.filters import Command
from aiogram.fsm.context import FSMContext
from aiogram.fsm.state import State, StatesGroup
from aiogram.types import CallbackQuery, InlineKeyboardButton, InlineKeyboardMarkup, Message

from bot.validators import validate_code, validate_link_code, validate_name, validate_phone
from bot.wa_client import WAClient, WAClientError

router = Router()
wa = WAClient()
repo = None
link_waiting: set[int] = set()
rate_actions: dict[int, deque[float]] = defaultdict(deque)
RATE_LIMIT = 5
RATE_WINDOW = 60.0
RATE_PRUNE_THRESHOLD = 1000


class Registration(StatesGroup):
    phone = State()
    method = State()
    requesting = State()
    code = State()
    name = State()
    registering = State()


def set_dependencies(repository):
    global repo
    repo = repository


def _prune_rate_actions(now: float) -> None:
    stale = [uid for uid, queue in rate_actions.items() if not queue or now - queue[-1] >= RATE_WINDOW]
    for uid in stale:
        rate_actions.pop(uid, None)


def allowed_action(telegram_id: int) -> bool:
    now = time.monotonic()
    if len(rate_actions) > RATE_PRUNE_THRESHOLD:
        _prune_rate_actions(now)
    queue = rate_actions[telegram_id]
    while queue and now - queue[0] >= RATE_WINDOW:
        queue.popleft()
    if len(queue) >= RATE_LIMIT:
        return False
    queue.append(now)
    return True


def method_keyboard():
    return InlineKeyboardMarkup(inline_keyboard=[
        [
            InlineKeyboardButton(text="SMS", callback_data="method:sms"),
            InlineKeyboardButton(text="Звонок", callback_data="method:voice"),
        ],
        [InlineKeyboardButton(text="Код не пришёл", callback_data="method:retry")],
    ])


def link_keyboard():
    return InlineKeyboardMarkup(inline_keyboard=[
        [InlineKeyboardButton(text="Привязать браузер", callback_data="link:start")]
    ])


def _is_expired(pair: dict | None) -> bool:
    if not pair:
        return True
    expires_at = pair.get("expires_at")
    if expires_at is None:
        return True
    if expires_at.tzinfo is None:
        expires_at = expires_at.replace(tzinfo=timezone.utc)
    return expires_at <= datetime.now(timezone.utc)


def _is_code_error(exc: WAClientError) -> bool:
    text = str(exc).lower()
    return exc.status_code in (410, 422) or any(
        marker in text for marker in ("неверный код", "код истёк", "code_invalid", "code_expired", "too_recent", "incorrect code")
    )


def _is_phone_unavailable(exc: WAClientError) -> bool:
    text = str(exc).lower()
    return exc.status_code == 409 or "номер уже используется" in text or "phone occupied" in text


def _is_missing_session(exc: WAClientError) -> bool:
    return exc.status_code == 404 or "not found" in str(exc).lower() or "не найден" in str(exc).lower()


@router.message(Command("start"))
async def start(message: Message, state: FSMContext):
    user_id = message.from_user.id
    existing = await repo.get_user(user_id)
    if existing:
        await state.clear()
        await message.answer("Сессия уже подключена. Команды: /status, /link, /logout")
        return

    # If the previous registration completed but its Telegram callback was
    # interrupted, recover the user row from the sidecar's durable owner record.
    try:
        recovered = await wa.status(user_id)
    except WAClientError:
        recovered = {}
    if recovered.get("device_id") and recovered.get("phone"):
        try:
            await repo.upsert_user(
                user_id,
                recovered["phone"],
                recovered["device_id"],
                recovered.get("push_name") or "User",
            )
            await repo.delete_pair_request(user_id)
        except Exception:
            await message.answer("WhatsApp-сессия найдена, но запись не восстановилась. Повтори /start ещё раз.")
            return
        await state.clear()
        await message.answer("Нашёл и восстановил существующую WhatsApp-сессию. Команды: /status, /link, /logout")
        return

    await repo.delete_pair_request(user_id)
    await state.clear()
    await state.set_state(Registration.phone)
    await message.answer("Отправь номер WhatsApp в международном формате, только цифры (8–15).")


@router.message(Command("status"))
async def status(message: Message):
    user = await repo.get_user(message.from_user.id)
    if not user:
        await message.answer("Сессия не найдена. Подключи номер командой /start.")
        return
    try:
        result = await wa.status(message.from_user.id)
        current = result.get("status", "unknown")
        if current == "not_found":
            await repo.delete_user(message.from_user.id)
            await message.answer("Сессия WhatsApp не найдена на сервере. Подключи номер заново: /start.")
            return
        await message.answer(f"Статус WhatsApp: {current}")
    except WAClientError as exc:
        await message.answer(f"Не удалось получить статус: {human_error(str(exc))}")


@router.message(Command("link"))
async def link(message: Message):
    if not await repo.get_user(message.from_user.id):
        await message.answer("Сначала подключи номер через /start.")
        return
    await message.answer("Чтобы привязать браузер, нажми кнопку ниже.", reply_markup=link_keyboard())


@router.callback_query(F.data == "link:start")
async def link_start(query: CallbackQuery):
    user_id = query.from_user.id
    if not await repo.get_user(user_id):
        await query.answer("Сначала подключи номер.", show_alert=True)
        return
    link_waiting.add(user_id)
    await query.answer()
    if query.message:
        await query.message.answer("Открой WhatsApp Web, выбери привязку по номеру и отправь сюда 8-символьный код.")


@router.message(Command("logout"))
async def logout(message: Message, state: FSMContext):
    user_id = message.from_user.id
    if not allowed_action(user_id):
        await message.answer("Лимит: 5 действий в минуту. Попробуй позже.")
        return
    try:
        await wa.logout(user_id)
    except WAClientError as exc:
        if not _is_missing_session(exc):
            await message.answer(f"Не удалось выйти: {human_error(str(exc))}")
            return
    await repo.delete_user(user_id)
    link_waiting.discard(user_id)
    await state.clear()
    await message.answer("WhatsApp-сессия удалена. Чтобы подключить номер заново, отправь /start.")


@router.callback_query(F.data.startswith("method:"))
async def choose_method(query: CallbackQuery, state: FSMContext):
    user_id = query.from_user.id
    current_state = await state.get_state()
    if current_state not in (Registration.method.state, Registration.code.state, Registration.name.state):
        await query.answer("Этот запрос уже обработан. Если нужно начать заново, отправь /start.", show_alert=True)
        return
    if not allowed_action(user_id):
        await query.answer("Лимит: 5 действий в минуту.", show_alert=True)
        return

    method = query.data.split(":", 1)[1]
    if method == "retry":
        method = "sms"
    if method not in ("sms", "voice"):
        await query.answer("Неизвестный способ получения кода.", show_alert=True)
        return
    data = await state.get_data()
    phone = data.get("phone")
    if not phone or not validate_phone(phone):
        await state.clear()
        await query.answer("Начни заново командой /start.", show_alert=True)
        return

    # Lock the FSM transition before making a slow network request. Duplicate
    # callback deliveries can no longer trigger multiple code requests.
    await state.set_state(Registration.requesting)
    try:
        await query.answer("Запрашиваю код…")
    except TelegramAPIError:
        # A callback may have expired while Telegram was retrying delivery.
        pass

    try:
        # Persist expiry/attempt metadata before sending the request. If the
        # sidecar rejects it, remove this provisional row again.
        await repo.save_pair_request(user_id, phone)
        await wa.request_code(user_id, phone, method)
    except Exception as exc:
        try:
            await repo.delete_pair_request(user_id)
        except Exception:
            pass
        if isinstance(exc, WAClientError) and _is_phone_unavailable(exc):
            await state.clear()
            if query.message:
                await query.message.answer(f"{human_error(str(exc))} Попробуй другой номер через /start.")
        else:
            await state.set_state(Registration.method)
            if query.message:
                await query.message.answer(f"Не удалось запросить код: {human_error(str(exc))}")
        return

    await state.set_state(Registration.code)
    if query.message:
        await query.message.answer(
            f"Запрос отправлен ({'SMS' if method == 'sms' else 'звонок'}). "
            "Введи 6-значный код из WhatsApp. Если код не придёт, выбери другой способ ниже.",
            reply_markup=method_keyboard(),
        )


@router.message(Registration.phone)
async def receive_phone(message: Message, state: FSMContext):
    phone = validate_phone((message.text or "").strip())
    if not phone:
        await message.answer("Номер должен содержать 8–15 цифр, только цифры и без начального 0.")
        return
    if await repo.get_user(message.from_user.id):
        await state.clear()
        await message.answer("У тебя уже есть активная сессия.")
        return
    await state.update_data(phone=phone, code=None, name=None)
    await state.set_state(Registration.method)
    await message.answer("Как получить код подтверждения?", reply_markup=method_keyboard())


@router.message(Registration.code)
async def receive_code(message: Message, state: FSMContext):
    user_id = message.from_user.id
    if not allowed_action(user_id):
        await message.answer("Лимит: 5 действий в минуту. Попробуй позже.")
        return
    code = (message.text or "").strip()
    if not validate_code(code):
        await message.answer("Код должен состоять ровно из 6 цифр.")
        return
    pair = await repo.get_pair_request(user_id)
    if _is_expired(pair):
        await repo.delete_pair_request(user_id)
        await state.set_state(Registration.method)
        await message.answer("Срок действия кода истёк. Запроси новый код.", reply_markup=method_keyboard())
        return
    attempts = await repo.increment_pair_attempts(user_id)
    if attempts is None or attempts > 5:
        await repo.delete_pair_request(user_id)
        await state.set_state(Registration.method)
        await message.answer("Слишком много попыток. Запроси новый код.", reply_markup=method_keyboard())
        return
    data = await state.get_data()
    if not data.get("phone") or data["phone"] != pair.get("phone"):
        await repo.delete_pair_request(user_id)
        await state.clear()
        await message.answer("Данные регистрации не совпадают. Начни заново командой /start.")
        return
    await state.update_data(code=code)
    await state.set_state(Registration.name)
    await message.answer("Теперь введи имя профиля WhatsApp (2–25 символов).", reply_markup=method_keyboard())


@router.message(Registration.name)
async def receive_name(message: Message, state: FSMContext):
    user_id = message.from_user.id
    name = validate_name(message.text or "")
    if not name:
        await message.answer("Имя должно содержать от 2 до 25 символов и не может быть шестизначным кодом.", reply_markup=method_keyboard())
        return
    if not allowed_action(user_id):
        await message.answer("Лимит: 5 действий в минуту. Попробуй позже.")
        return

    data = await state.get_data()
    phone, code = data.get("phone"), data.get("code")
    if not phone or not code:
        await state.clear()
        await message.answer("Данные регистрации потеряны. Начни заново командой /start.")
        return

    # A previous request may have completed at WhatsApp while the HTTP
    # response or DB write failed. Detect the already-created device first;
    # this makes retrying the same name safe and avoids consuming the code twice.
    try:
        current = await wa.status(user_id)
    except WAClientError:
        current = {}
    if current.get("device_id"):
        try:
            await repo.upsert_user(user_id, phone, current["device_id"], name)
            await repo.delete_pair_request(user_id)
        except Exception:
            await message.answer("WhatsApp уже зарегистрирован, но не удалось сохранить запись. Повтори отправку имени ещё раз.")
            return
        await state.clear()
        await message.answer("Готово. WhatsApp-сессия подключена.", reply_markup=link_keyboard())
        return

    pair = await repo.get_pair_request(user_id)
    if _is_expired(pair) or not pair or pair.get("phone") != phone:
        await repo.delete_pair_request(user_id)
        await state.update_data(code=None)
        await state.set_state(Registration.method)
        await message.answer("Код истёк или больше не действителен. Запроси новый код.", reply_markup=method_keyboard())
        return

    await state.set_state(Registration.registering)
    try:
        registration = await wa.register(user_id, phone, code, name)
        device_id = registration.get("device_id") or None
        if not device_id:
            # A successful registration without a persistent device identifier
            # cannot be safely restored after a process restart.
            raise WAClientError("sidecar returned no device_id")
        await repo.upsert_user(user_id, phone, device_id, name)
        await repo.delete_pair_request(user_id)
    except WAClientError as exc:
        if _is_phone_unavailable(exc):
            await repo.delete_pair_request(user_id)
            await state.clear()
            await message.answer(f"{human_error(str(exc))} Попробуй другой номер через /start.")
            return
        if _is_code_error(exc):
            await repo.delete_pair_request(user_id)
            await state.update_data(code=None)
            await state.set_state(Registration.method)
            await message.answer(
                f"{human_error(str(exc))}. Запроси новый код по SMS или звонком.",
                reply_markup=method_keyboard(),
            )
            return
        await state.set_state(Registration.name)
        await message.answer(
            f"Не удалось завершить подключение: {human_error(str(exc))}. "
            "Код и имя сохранены в диалоге — попробуй отправить имя ещё раз."
        )
        return
    except Exception:
        # The WhatsApp device may already be registered. Keep the FSM data so
        # the status-recovery path above can repair the local user row.
        await state.set_state(Registration.name)
        await message.answer(
            "WhatsApp ответил, но локально не удалось сохранить сессию. "
            "Повтори отправку имени — я проверю состояние и восстановлю запись."
        )
        return

    await state.clear()
    await message.answer("Готово. WhatsApp-сессия подключена.", reply_markup=link_keyboard())


@router.message()
async def receive_other_text(message: Message, state: FSMContext):
    user_id = message.from_user.id
    if user_id in link_waiting:
        code = validate_link_code(message.text or "")
        if not code:
            await message.answer("Код привязки должен содержать 8 букв или цифр.")
            return
        if not allowed_action(user_id):
            await message.answer("Лимит: 5 действий в минуту. Попробуй позже.")
            return
        try:
            await wa.approve_link(user_id, code)
            link_waiting.discard(user_id)
            await message.answer("Запрос на привязку отправлен. Ожидаю подтверждения WhatsApp Web.")
        except WAClientError as exc:
            error = str(exc)
            if any(marker in error.lower() for marker in ("срок действия", "нет ожидающего", "no pending", "expired")):
                link_waiting.discard(user_id)
            await message.answer(human_error(error))
        return
    await message.answer("Используй /start, /status, /link или /logout.")


def human_error(error: str) -> str:
    value = error.lower()
    if "номер уже используется" in value or "phone occupied" in value or "phone is used" in value:
        return "Этот номер уже зарегистрирован или временно заблокирован WhatsApp."
    if any(marker in value for marker in ("неверный код", "code_invalid", "incorrect code", "invalid code")):
        return "Код неверный. Проверь последние 6 цифр из SMS или звонка."
    if any(marker in value for marker in ("код истёк", "code_expired", "too recent", "expired")):
        return "Код истёк. Запроси новый код."
    if "temporarily_unavailable" in value:
        retry_match = re.search(r"retry_after=(\d+)", value)
        if retry_match:
            seconds = int(retry_match.group(1))
            wait = f"{(seconds + 3599) // 3600} ч." if seconds >= 3600 else f"{max(1, (seconds + 59) // 60)} мин."
            return f"WhatsApp временно не принимает запросы на код. Повтори через {wait} или попробуй способ «Звонок»."
        return "WhatsApp временно не принимает запросы на код. Попробуй позже или выбери способ «Звонок»."
    if "wa_android_apk_material_json" in value:
        return "Не настроен WA_ANDROID_APK_MATERIAL_JSON в переменных окружения Render. Добавь JSON-материал официального WhatsApp APK и перезапусти сервис."
    if "attest" in value:
        return "WhatsApp отклонил attestation. Проверь WA_ANDROID_APK_MATERIAL_JSON и WA_ATTESTATION_TOKEN в настройках сервиса."
    if "unauthorized" in value or "401" in value:
        return "Внутренняя авторизация sidecar не настроена. Проверь INTERNAL_SECRET у Python и Go."
    if any(marker in value for marker in ("timeout", "timed out", "тайм-аут", "unavailable", "недоступен", "connection", "соединени")):
        return "Сервис WhatsApp временно недоступен. Подожди немного и повтори отправку имени."
    return error

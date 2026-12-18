from collections import defaultdict, deque
from datetime import datetime, timezone
import time
import re

from aiogram import F, Router
from aiogram.filters import Command
from aiogram.exceptions import TelegramBadRequest
from aiogram.fsm.context import FSMContext
from aiogram.fsm.state import State, StatesGroup
from aiogram.types import CallbackQuery, InlineKeyboardButton, InlineKeyboardMarkup, Message

from bot.validators import validate_phone, validate_code, validate_link_code, validate_name
from bot.wa_client import WAClient, WAClientError

router = Router()
wa = WAClient()
repo = None
link_waiting: set[int] = set()
rate_actions: dict[int, deque[float]] = defaultdict(deque)

class Registration(StatesGroup):
    phone = State()
    method = State()
    code = State()
    name = State()

def set_dependencies(repository):
    global repo
    repo = repository

def allowed_action(telegram_id: int) -> bool:
    now = time.monotonic()
    q = rate_actions[telegram_id]
    while q and now - q[0] >= 60:
        q.popleft()
    if len(q) >= 5:
        return False
    q.append(now)
    return True

def method_keyboard():
    return InlineKeyboardMarkup(inline_keyboard=[
        [InlineKeyboardButton(text="SMS", callback_data="method:sms"),
         InlineKeyboardButton(text="Звонок", callback_data="method:voice")],
        [InlineKeyboardButton(text="Код не пришёл", callback_data="method:retry")],
    ])

def link_keyboard():
    return InlineKeyboardMarkup(inline_keyboard=[[InlineKeyboardButton(text="Link", callback_data="link:start")]])

@router.message(Command("start"))
async def start(message: Message, state: FSMContext):
    existing = await repo.get_user(message.from_user.id)
    if existing:
        await message.answer("Сессия уже подключена. Команды: /status, /link, /logout")
        return
    await state.clear()
    await state.set_state(Registration.phone)
    await message.answer("Отправь номер WhatsApp в международном формате, только цифры (8–15).")

@router.message(Command("status"))
async def status(message: Message):
    if not await repo.get_user(message.from_user.id):
        await message.answer("Сессия не найдена.")
        return
    try:
        result = await wa.status(message.from_user.id)
        await message.answer(f"Статус: {result.get('status', 'unknown')}")
    except WAClientError as exc:
        await message.answer(f"Не удалось получить статус: {exc}")

@router.message(Command("link"))
async def link(message: Message):
    if not await repo.get_user(message.from_user.id):
        await message.answer("Сначала подключи номер через /start.")
        return
    await message.answer("Чтобы привязать браузер, нажми Link.", reply_markup=link_keyboard())

@router.callback_query(F.data == "link:start")
async def link_start(query: CallbackQuery):
    user_id = query.from_user.id
    if not await repo.get_user(user_id):
        await query.answer("Сначала подключи номер.", show_alert=True)
        return
    link_waiting.add(user_id)
    await query.message.answer("Открой WhatsApp Web, введи номер и отправь сюда 8-символьный код.")
    await query.answer()

@router.message(Command("logout"))
async def logout(message: Message, state: FSMContext):
    if not allowed_action(message.from_user.id):
        await message.answer("Лимит: 5 действий в минуту.")
        return
    try:
        await wa.logout(message.from_user.id)
    except WAClientError as exc:
        await message.answer(f"Ошибка выхода: {exc}")
        return
    await repo.delete_user(message.from_user.id)
    link_waiting.discard(message.from_user.id)
    await state.clear()
    await message.answer("Сессия удалена.")

@router.callback_query(F.data.startswith("method:"))
async def choose_method(query: CallbackQuery, state: FSMContext):
    user_id = query.from_user.id
    if not allowed_action(user_id):
        await query.answer("Лимит: 5 действий в минуту.", show_alert=True)
        return
    method = query.data.split(":", 1)[1]
    if method == "retry":
        method = "sms"
    phone = (await state.get_data()).get("phone")
    if not phone:
        await query.answer("Начни заново командой /start.", show_alert=True)
        return
    # Acknowledge the Telegram callback before the potentially slow WhatsApp
    # registration request. Telegram expires callback queries after a short
    # period; answering only after the sidecar call causes "query is too old".
    try:
        await query.answer("Обрабатываю запрос…")
    except TelegramBadRequest as exc:
        # The callback may already have expired. Continue the operation, but
        # never try to answer this callback again after the network request.
        if "query is too old" not in str(exc).lower():
            raise

    try:
        await wa.request_code(user_id, phone, method)
        await repo.save_pair_request(user_id, phone)
    except Exception as exc:
        await query.message.answer(f"Не удалось запросить код: {human_error(str(exc))}")
        return
    await state.set_state(Registration.code)
    await query.message.answer("Введи 6-значный код из WhatsApp.")

@router.message(Registration.phone)
async def receive_phone(message: Message, state: FSMContext):
    phone = validate_phone((message.text or "").strip())
    if not phone:
        await message.answer("Номер должен содержать 8–15 цифр и не начинаться с 0.")
        return
    if await repo.get_user(message.from_user.id):
        await message.answer("У тебя уже есть активная сессия.")
        await state.clear()
        return
    await state.update_data(phone=phone)
    await state.set_state(Registration.method)
    await message.answer("Как получить код?", reply_markup=method_keyboard())

@router.message(Registration.code)
async def receive_code(message: Message, state: FSMContext):
    if not allowed_action(message.from_user.id):
        await message.answer("Лимит: 5 действий в минуту.")
        return
    code = (message.text or "").strip()
    if not validate_code(code):
        await message.answer("Код должен состоять из 6 цифр.")
        return
    pair = await repo.get_pair_request(message.from_user.id)
    if not pair or pair["expires_at"] < datetime.now(timezone.utc):
        await repo.delete_pair_request(message.from_user.id)
        await state.set_state(Registration.method)
        await message.answer("Код истёк, запроси новый.", reply_markup=method_keyboard())
        return
    attempts = await repo.increment_pair_attempts(message.from_user.id)
    if attempts and attempts > 5:
        await message.answer("Слишком много попыток. Запроси новый код.")
        return
    # Do not register with a placeholder name. The WhatsApp /register
    # request itself requires the profile name, so collect it before consuming
    # the one-time verification code.
    await state.update_data(code=code)
    await state.set_state(Registration.name)
    await message.answer("Код принят. Теперь введи имя профиля (2–25 символов).")

@router.message(Registration.name)
async def receive_name(message: Message, state: FSMContext):
    name = validate_name(message.text or "")
    if not name:
        await message.answer("Имя должно содержать 2–25 символов.")
        return
    if not allowed_action(message.from_user.id):
        await message.answer("Лимит: 5 действий в минуту.")
        return
    data = await state.get_data()
    phone = data.get("phone")
    code = data.get("code")
    if not phone or not code:
        await state.clear()
        await message.answer("Данные регистрации потеряны. Начни заново командой /start.")
        return
    try:
        registration = await wa.register(message.from_user.id, phone, code, name)
        device_id = registration.get("device_id") or None
        await repo.upsert_user(message.from_user.id, phone, device_id, name)
        await repo.delete_pair_request(message.from_user.id)
    except WAClientError as exc:
        error = str(exc)
        friendly = human_error(error)
        if "неверный код" in friendly.lower() or "код истёк" in friendly.lower():
            await repo.delete_pair_request(message.from_user.id)
            await state.update_data(code=None)
            await state.set_state(Registration.method)
            await message.answer(
                f"{friendly}. Запроси новый код по SMS или звонком.",
                reply_markup=method_keyboard(),
            )
            return
        await message.answer(f"Не удалось подключить WhatsApp: {friendly}")
        return
    await state.clear()
    await message.answer("Готово. WhatsApp-сессия подключена.", reply_markup=link_keyboard())

@router.message()
async def receive_other_text(message: Message):
    user_id = message.from_user.id
    if user_id in link_waiting:
        code = validate_link_code(message.text or "")
        if not code:
            await message.answer("Код привязки должен содержать 8 букв или цифр.")
            return
        if not allowed_action(user_id):
            await message.answer("Лимит: 5 действий в минуту.")
            return
        try:
            await wa.approve_link(user_id, code)
            link_waiting.discard(user_id)
            await message.answer("Запрос на привязку отправлен. Ожидаю подтверждения WhatsApp Web.")
        except WAClientError as exc:
            error = str(exc)
            if "срок действия" in error.lower() or "нет ожидающего" in error.lower() or "no pending" in error.lower():
                link_waiting.discard(user_id)
            await message.answer(human_error(error))
        return
    await message.answer("Используй /start, /status, /link или /logout.")

def human_error(error: str) -> str:
    value = error.lower()
    if "номер уже используется" in value or ("phone" in value and ("occupied" in value or "used" in value)):
        return "номер занят"
    if "invalid" in value or "incorrect" in value:
        return "неверный код"
    if "код истёк" in value or "expired" in value or "too recent" in value:
        return "код истёк, запроси новый"
    if "temporarily_unavailable" in value:
        retry_match = re.search(r"retry_after=(\d+)", value)
        if retry_match:
            seconds = int(retry_match.group(1))
            if seconds >= 3600:
                wait = f"{(seconds + 3599) // 3600} ч."
            else:
                wait = f"{max(1, (seconds + 59) // 60)} мин."
            return f"WhatsApp временно не принимает запросы на код. Повтори через {wait} или попробуй способ «Звонок»."
        return "WhatsApp временно не принимает запросы на код. Попробуй позже или выбери способ «Звонок»."
    if "attest" in value:
        return "сервер требует attestation, попробуй позже"
    if "срок действия" in value or "pending link" in value or "нет ожидающего" in value:
        return "код устарел, начни заново"
    return error

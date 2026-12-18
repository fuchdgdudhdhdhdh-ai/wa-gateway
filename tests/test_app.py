from bot.app import app

def test_health_route_is_registered():
    assert any(getattr(route, "path", None) == "/healthz" for route in app.routes)

def test_internal_routes_are_registered():
    paths = {getattr(route, "path", None) for route in app.routes}
    assert {"/internal/link-request", "/internal/link-success", "/internal/status"} <= paths


def test_internal_auth_rejects_missing_or_wrong_secret(monkeypatch):
    import pytest
    from dataclasses import replace
    from fastapi import HTTPException
    from bot import app as app_module

    monkeypatch.setattr(app_module, "config", replace(app_module.config, internal_secret="expected-secret"))
    with pytest.raises(HTTPException) as missing:
        app_module.internal_auth(None)
    assert missing.value.status_code == 401
    with pytest.raises(HTTPException) as wrong:
        app_module.internal_auth("wrong-secret")
    assert wrong.value.status_code == 401
    app_module.internal_auth("expected-secret")


def test_update_user_id_extracts_message_and_callback_users():
    from bot.app import update_user_id

    assert update_user_id({"message": {"from": {"id": 123}}}) == 123
    assert update_user_id({"callback_query": {"from": {"id": 456}}}) == 456
    assert update_user_id({"message": {"from": {"id": "123"}}}) is None


def test_process_update_serializes_updates_for_same_user(monkeypatch):
    import asyncio
    from bot import app as app_module

    events = []

    async def fake_feed(bot, data):
        events.append(("start", data["update_id"]))
        await asyncio.sleep(0.01)
        events.append(("end", data["update_id"]))

    monkeypatch.setattr(app_module.dispatcher, "feed_raw_update", fake_feed)
    monkeypatch.setattr(app_module, "telegram_bot", object())
    app_module._user_locks.clear()

    async def scenario():
        results = await asyncio.gather(
            app_module.process_update({"update_id": 1, "message": {"from": {"id": 77}}}),
            app_module.process_update({"update_id": 2, "message": {"from": {"id": 77}}}),
        )
        return results

    assert asyncio.run(scenario()) == [True, True]
    assert events in (
        [("start", 1), ("end", 1), ("start", 2), ("end", 2)],
        [("start", 2), ("end", 2), ("start", 1), ("end", 1)],
    )
    assert 77 not in app_module._user_locks

import asyncio
import os

import pytest

from bot.repo import Repository, SchemaValidationError


def test_empty_database_url_raises_typed_schema_error():
    with pytest.raises(SchemaValidationError):
        asyncio.run(Repository.connect(""))


@pytest.mark.skipif(not os.getenv("WA_GATEWAY_TEST_DATABASE_URL"), reason="WA_GATEWAY_TEST_DATABASE_URL is not configured")
def test_postgres_migrations_and_repository_roundtrip():
    async def scenario():
        repository = await Repository.connect(os.environ["WA_GATEWAY_TEST_DATABASE_URL"])
        telegram_id = 987654321012345
        device_id = "15551234567@s.whatsapp.net"
        try:
            await repository.delete_user(telegram_id)
            await repository.upsert_user(telegram_id, "15551234567", device_id, "Integration")
            user = await repository.get_user(telegram_id)
            assert user is not None
            assert user["phone"] == "15551234567"
            assert user["device_id"] == device_id
            assert user["push_name"] == "Integration"
            assert await repository.find_telegram_by_device(device_id) == telegram_id
            restored = await repository.get_user_by_device(device_id)
            assert restored is not None
            assert restored["phone"] == "15551234567"
            assert restored["push_name"] == "Integration"

            # Older deployments may have only the legacy jid column populated.
            async with repository.pool.acquire() as conn:
                await conn.execute("UPDATE users SET device_id=NULL WHERE telegram_id=$1", telegram_id)
            legacy = await repository.get_user_by_device(device_id)
            assert legacy is not None
            assert legacy["telegram_id"] == telegram_id

            await repository.set_device_id(telegram_id, "15557654321@s.whatsapp.net")
            assert await repository.find_telegram_by_device("15557654321@s.whatsapp.net") == telegram_id

            await repository.save_pair_request(telegram_id, "15551234567")
            request = await repository.get_pair_request(telegram_id)
            assert request is not None
            assert request["attempts"] == 0
            assert request["expires_at"] > request["issued_at"]
            assert await repository.increment_pair_attempts(telegram_id) == 1

            await repository.delete_pair_request(telegram_id)
            assert await repository.get_pair_request(telegram_id) is None
        finally:
            await repository.delete_user(telegram_id)
            await repository.close()

    asyncio.run(scenario())

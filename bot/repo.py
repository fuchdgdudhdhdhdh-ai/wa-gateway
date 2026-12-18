from __future__ import annotations
from pathlib import Path
from typing import Any
import asyncpg

class SchemaValidationError(RuntimeError):
    """Database migration or schema validation failed."""

class Repository:
    def __init__(self, pool: asyncpg.Pool):
        self.pool = pool

    @classmethod
    async def connect(cls, database_url: str) -> "Repository":
        if not database_url:
            raise SchemaValidationError("DATABASE_URL is empty")
        pool = await asyncpg.create_pool(database_url, min_size=1, max_size=10, command_timeout=30)
        repo = cls(pool)
        try:
            await repo.migrate()
            return repo
        except Exception as exc:
            await pool.close()
            if isinstance(exc, SchemaValidationError):
                raise
            raise SchemaValidationError(f"database migration failed: {exc}") from exc

    async def migrate(self) -> None:
        sql = Path("db/migrations.sql").read_text(encoding="utf-8")
        async with self.pool.acquire() as conn:
            await conn.execute(sql)
            expected = {
                "users": {"telegram_id", "phone", "jid", "push_name", "device_id", "created_at"},
                "pair_requests": {"telegram_id", "phone", "attempts", "issued_at", "expires_at"},
                "wa_gateway_device_owners": {"telegram_id", "device_id", "phone", "push_name", "updated_at"},
            }
            for table, columns in expected.items():
                rows = await conn.fetch(
                    "SELECT column_name FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=$1",
                    table,
                )
                missing = columns - {row["column_name"] for row in rows}
                if missing:
                    raise SchemaValidationError(f"{table} missing columns: {', '.join(sorted(missing))}")

    async def close(self):
        await self.pool.close()

    async def get_user(self, telegram_id: int) -> dict[str, Any] | None:
        async with self.pool.acquire() as conn:
            row = await conn.fetchrow("SELECT * FROM users WHERE telegram_id=$1", telegram_id)
            return dict(row) if row else None

    async def upsert_user(self, telegram_id: int, phone: str, device_id: str | None, push_name: str):
        async with self.pool.acquire() as conn:
            await conn.execute(
                """INSERT INTO users(telegram_id,phone,jid,device_id,push_name) VALUES($1,$2,$3,$3,$4)
                   ON CONFLICT(telegram_id) DO UPDATE SET phone=EXCLUDED.phone,
                   jid=COALESCE(EXCLUDED.jid,users.jid),
                   device_id=COALESCE(EXCLUDED.device_id,users.device_id),push_name=EXCLUDED.push_name""",
                telegram_id, phone, device_id, push_name,
            )

    async def set_device_id(self, telegram_id: int, device_id: str):
        async with self.pool.acquire() as conn:
            await conn.execute("UPDATE users SET jid=$2,device_id=$2 WHERE telegram_id=$1", telegram_id, device_id)

    async def get_user_by_device(self, device_id: str) -> dict[str, Any] | None:
        async with self.pool.acquire() as conn:
            row = await conn.fetchrow("SELECT * FROM users WHERE device_id=$1 OR jid=$1 ORDER BY CASE WHEN device_id=$1 THEN 1 ELSE 0 END DESC LIMIT 1", device_id)
            return dict(row) if row else None

    async def find_telegram_by_device(self, device_id: str) -> int | None:
        user = await self.get_user_by_device(device_id)
        return user["telegram_id"] if user else None

    async def delete_user(self, telegram_id: int):
        async with self.pool.acquire() as conn:
            await conn.execute("DELETE FROM users WHERE telegram_id=$1", telegram_id)
            await conn.execute("DELETE FROM pair_requests WHERE telegram_id=$1", telegram_id)

    async def save_pair_request(self, telegram_id: int, phone: str):
        async with self.pool.acquire() as conn:
            await conn.execute(
                """INSERT INTO pair_requests(telegram_id,phone,attempts,issued_at,expires_at)
                   VALUES($1,$2,0,now(),now()+interval '5 minutes')
                   ON CONFLICT(telegram_id) DO UPDATE SET phone=EXCLUDED.phone,attempts=0,
                   issued_at=now(),expires_at=now()+interval '5 minutes'""",
                telegram_id, phone,
            )

    async def get_pair_request(self, telegram_id: int):
        async with self.pool.acquire() as conn:
            row = await conn.fetchrow("SELECT * FROM pair_requests WHERE telegram_id=$1", telegram_id)
            return dict(row) if row else None

    async def increment_pair_attempts(self, telegram_id: int):
        async with self.pool.acquire() as conn:
            return await conn.fetchval(
                "UPDATE pair_requests SET attempts=attempts+1 WHERE telegram_id=$1 RETURNING attempts",
                telegram_id,
            )

    async def delete_pair_request(self, telegram_id: int):
        async with self.pool.acquire() as conn:
            await conn.execute("DELETE FROM pair_requests WHERE telegram_id=$1", telegram_id)

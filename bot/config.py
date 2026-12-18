import os
from dataclasses import dataclass

@dataclass(frozen=True)
class Config:
    bot_token: str = os.getenv("BOT_TOKEN", "")
    database_url: str = os.getenv("DATABASE_URL", "")
    internal_secret: str = os.getenv("INTERNAL_SECRET", "")
    webhook_secret: str = os.getenv("WEBHOOK_SECRET", "")
    webhook_url: str = os.getenv("WEBHOOK_URL", "")
    wa_url: str = os.getenv("WA_SIDECAR_URL", "http://127.0.0.1:8765")

config = Config()

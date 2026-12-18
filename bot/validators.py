import re
import unicodedata


def validate_phone(value: str) -> str | None:
    if not isinstance(value, str) or not re.fullmatch(r"[0-9]{8,15}", value) or value.startswith("0"):
        return None
    return value


def validate_code(value: str) -> bool:
    return isinstance(value, str) and bool(re.fullmatch(r"[0-9]{6}", value))


def validate_link_code(value: str) -> str | None:
    if not isinstance(value, str):
        return None
    code = value.strip().replace("-", "").replace(" ", "").upper()
    return code if re.fullmatch(r"[A-Z0-9]{8}", code) else None


def validate_name(value: str) -> str | None:
    if not isinstance(value, str):
        return None
    value = value.strip()
    if not 2 <= len(value) <= 25 or re.fullmatch(r"[0-9]{6}", value):
        return None
    if any(unicodedata.category(char) == "Cc" for char in value):
        return None
    return value

import re

def validate_phone(value: str) -> str | None:
    if not value.isdigit() or not 8 <= len(value) <= 15 or value.startswith("0"):
        return None
    return value

def validate_code(value: str) -> bool:
    return bool(re.fullmatch(r"\d{6}", value))

def validate_link_code(value: str) -> str | None:
    code = value.strip().replace("-", "").replace(" ", "").upper()
    return code if len(code) == 8 and code.isalnum() else None

def validate_name(value: str) -> str | None:
    value = value.strip()
    return value if 2 <= len(value) <= 25 else None

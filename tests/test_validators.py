from bot.validators import validate_phone, validate_code, validate_link_code, validate_name

def test_phone_validation(valid_phone):
    assert validate_phone(valid_phone) == valid_phone
    assert validate_phone("١٢٣٤٥٦٧٨٩") is None
    assert validate_phone("0123456789") is None
    assert validate_phone("1234567") is None
    assert validate_phone("1234567890123456") is None
    assert validate_phone("+15551234567") is None

def test_code_validation():
    assert validate_code("123456")
    assert not validate_code("12345")
    assert not validate_code("12345a")
    assert not validate_code("١٢٣٤٥٦")

def test_link_code_validation():
    assert validate_link_code("ABCD-1234") == "ABCD1234"
    assert validate_link_code("ABCD１２３４") is None
    assert validate_link_code("1234567") is None

def test_name_validation():
    assert validate_name("User") == "User"
    assert validate_name("x") is None
    assert validate_name("123456") is None
    assert validate_name("x" * 26) is None


def test_human_error_for_temporary_whatsapp_unavailability():
    from bot.handlers import human_error

    message = human_error("отказ сервера: temporarily_unavailable")
    assert "WhatsApp временно не принимает запросы" in message
    assert "Звонок" in message


def test_human_error_includes_whatsapp_retry_after():
    from bot.handlers import human_error

    message = human_error("temporarily_unavailable (retry_after=3600)")
    assert "через 1 ч." in message


def test_name_rejects_control_characters():
    assert validate_name("Alice")
    assert validate_name("bad\nname") is None


def test_validators_reject_non_string_inputs():
    assert validate_phone(None) is None
    assert not validate_code(None)
    assert validate_link_code(None) is None
    assert validate_name(None) is None

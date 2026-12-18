from bot.handlers import allowed_action, rate_actions
from bot.validators import validate_phone, validate_code

def test_registration_input_guards():
    assert validate_phone("447700900123")
    assert not validate_phone("0447700900123")
    assert validate_code("123456")

def test_rate_limit_five_per_minute():
    user_id = 987654321
    rate_actions.pop(user_id, None)
    assert all(allowed_action(user_id) for _ in range(5))
    assert not allowed_action(user_id)
    rate_actions.pop(user_id, None)

from datetime import datetime, timedelta, timezone

from bot.handlers import _is_code_error, _is_expired, _is_phone_unavailable
from bot.wa_client import WAClientError


def test_registration_code_error_classification():
    assert _is_code_error(WAClientError("bad code", status_code=422))
    assert _is_code_error(WAClientError("code expired", status_code=410))
    assert _is_code_error(WAClientError("too_recent"))
    assert not _is_code_error(WAClientError("sidecar unavailable", status_code=502))
    assert not _is_code_error(WAClientError("unauthorized", status_code=401))


def test_phone_unavailable_is_not_misclassified_as_code_error():
    assert _is_phone_unavailable(WAClientError("номер уже используется", status_code=409))
    assert not _is_phone_unavailable(WAClientError("неверный код", status_code=422))


def test_pair_request_expiry_handles_missing_and_naive_datetimes():
    assert _is_expired(None)
    assert _is_expired({})
    assert _is_expired({"expires_at": datetime.now(timezone.utc) - timedelta(seconds=1)})
    assert not _is_expired({"expires_at": datetime.now(timezone.utc) + timedelta(minutes=5)})
    assert not _is_expired({"expires_at": datetime.utcnow() + timedelta(minutes=5)})

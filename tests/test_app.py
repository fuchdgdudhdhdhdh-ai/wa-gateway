from bot.app import app

def test_health_route_is_registered():
    assert any(getattr(route, "path", None) == "/healthz" for route in app.routes)

def test_internal_routes_are_registered():
    paths = {getattr(route, "path", None) for route in app.routes}
    assert {"/internal/link-request", "/internal/link-success", "/internal/status"} <= paths

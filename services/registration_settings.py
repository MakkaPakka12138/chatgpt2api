"""Registration supply policy shared by configuration and the scheduler."""
from urllib.parse import urlsplit


def normalize_registration(value):
    source = value if isinstance(value, dict) else {}
    result = {
        "base_url": str(source.get("base_url") or "").strip().rstrip("/"),
        "api_key": str(source.get("api_key") or "").strip(),
    }
    for field, default in (("enabled", False), ("want_refresh_token", False)):
        raw = source.get(field, default)
        result[field] = raw.lower() in {"true", "1", "yes", "on"} if isinstance(raw, str) else bool(raw)
    for field, default, minimum, maximum in (
        ("min_ready_accounts", 5, 0, 100), ("min_ready_quota", 3, 1, 25),
        ("max_concurrency", 3, 1, 20), ("generation_concurrency", 3, 1, 16),
        ("account_capacity", 25, 1, 1000), ("registration_seconds", 90, 1, 900),
        ("success_rate_percent", 80, 1, 100), ("warmup_seconds", 300, 30, 3600),
        ("account_wait_seconds", 900, 30, 7200), ("failure_backoff_seconds", 300, 10, 3600),
    ):
        try:
            result[field] = min(maximum, max(minimum, int(source.get(field, default))))
        except (ValueError, TypeError, OverflowError):
            result[field] = default
    return result


def public_registration(settings):
    return {**settings, "api_key": "", "has_api_key": bool(settings.get("api_key"))}


def validate_registration(settings):
    if settings["min_ready_quota"] > settings["account_capacity"]:
        raise ValueError("每号储备额度不能超过新账号预计额度")
    if settings["base_url"]:
        url = urlsplit(settings["base_url"])
        if url.scheme not in {"http", "https"} or not url.hostname or url.username or url.password or url.query or url.fragment:
            raise ValueError("注册服务地址必须是 HTTP(S) 服务根地址，凭证请填写在服务密钥中")
    if settings["enabled"] and (not settings["base_url"] or not settings["api_key"]):
        raise ValueError("启用自动补号前请填写注册服务地址和服务密钥")

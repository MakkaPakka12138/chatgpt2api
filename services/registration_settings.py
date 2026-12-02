"""Registration supply policy shared by configuration and the scheduler."""
from urllib.parse import urlsplit


def _as_bool(raw, default: bool = False) -> bool:
    if isinstance(raw, str):
        return raw.strip().lower() in {"true", "1", "yes", "on"}
    if raw is None:
        return default
    return bool(raw)


def normalize_registration(value):
    source = value if isinstance(value, dict) else {}
    result = {
        "base_url": str(source.get("base_url") or "").strip().rstrip("/"),
        "api_key": str(source.get("api_key") or "").strip(),
    }
    # 补号拆成两个独立开关：
    #   patrol_enabled  巡查补号：定期检查，补足「最低可用账号数」及储备额度
    #   demand_enabled  按需补号：有图片任务、账号额度不够时才注册
    # 老配置只有 enabled，此时两个开关都跟随它，行为与升级前一致。
    legacy_enabled = source.get("enabled")
    result["patrol_enabled"] = _as_bool(
        source.get("patrol_enabled", legacy_enabled), False
    )
    result["demand_enabled"] = _as_bool(
        source.get("demand_enabled", legacy_enabled), False
    )
    # enabled 保留为派生值（任一开关打开即视为启用），兼容旧调用方与状态展示
    result["enabled"] = result["demand_enabled"] or result["patrol_enabled"]
    result["want_refresh_token"] = _as_bool(source.get("want_refresh_token"), False)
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

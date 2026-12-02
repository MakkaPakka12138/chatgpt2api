"""Persistent, bounded demand-driven registration; B remains the sole policy owner."""
from __future__ import annotations

import copy
import json
import math
import threading
import time
import uuid

from curl_cffi import requests

from services.account_service import account_service
from services.config import DATA_DIR, config
from services.account_selection_errors import validation_diagnostic
from utils.log import logger


class AccountSupplyService:
    def __init__(self):
        self.path = DATA_DIR / "registration_orders.json"
        self._lock = threading.RLock()
        self._wake = threading.Event()
        self._thread = None
        self._demand = lambda: {"pending_images": 0, "image_rate": 0.0}
        self._failures = 0
        self._backoff_until = 0.0
        self._error = ""
        self._state = {}
        self._storage_ok = True
        try:
            orders = json.loads(self.path.read_text(encoding="utf-8"))
            self._orders = {key: value for key, value in orders.items() if isinstance(value, dict)}
        except FileNotFoundError:
            self._orders = {}
        except (OSError, ValueError, AttributeError):
            self._orders = {}
            self._storage_ok = False
            self._error = "注册调度记录无法读取，已暂停自动补号，避免重复注册"

    def _save(self):
        self.path.parent.mkdir(parents=True, exist_ok=True)
        temporary = self.path.with_suffix(".tmp")
        temporary.write_text(json.dumps(self._orders, ensure_ascii=False, indent=2), encoding="utf-8")
        temporary.replace(self.path)

    def wake(self):
        self._wake.set()

    def status(self):
        with self._lock:
            return {**copy.deepcopy(self._state), "last_error": self._error,
                    "backoff_until": self._backoff_until,
                    "registration_inflight": sum(item["status"] in {"submitting", "running", "validating"} for item in self._orders.values()),
                    "registrations": [dict(item) for item in self._orders.values()][-20:]}

    def start(self, stop_event, demand_provider):
        self._demand = demand_provider
        def worker():
            while not stop_event.is_set():
                try:
                    self._tick()
                except Exception as exc:
                    with self._lock:
                        self._error = validation_diagnostic(exc, "")["error"]
                    logger.warning({"event": "account_supply_tick_failed", "error_type": type(exc).__name__})
                self._wake.wait(3)
                self._wake.clear()
        self._thread = threading.Thread(target=worker, name="account-supply", daemon=True)
        self._thread.start()
        return self._thread

    def _request(self, settings, order, method):
        base = order["base_url"]
        headers = {"Authorization": f"Bearer {settings['api_key']}"}
        with requests.Session(trust_env=False) as session:
            if method == "POST":
                response = session.post(f"{base}/api/integration/registrations", headers=headers,
                    json={"request_id": order["request_id"], "want_refresh_token": settings["want_refresh_token"]}, timeout=15)
            else:
                response = session.get(f"{base}/api/integration/registrations/{order['request_id']}", headers=headers, timeout=15)
        if response.status_code == 429:
            return None
        if response.status_code == 404 and method == "GET":
            # Re-submit the same id after an uncertain network response, never a new id.
            if settings["enabled"]:
                return self._request(settings, order, "POST")
            return {"request_id": order["request_id"], "status": "not_submitted"}
        if response.status_code >= 400:
            raise RuntimeError(f"注册服务返回 HTTP {response.status_code}，请检查连接、邮箱来源及服务密钥")
        result = response.json()
        if not isinstance(result, dict) or result.get("request_id") != order["request_id"]:
            raise RuntimeError("注册服务返回了不匹配的 request_id")
        return result

    def _finish(self, order, error=""):
        if error:
            error = validation_diagnostic(RuntimeError(error), "")["error"][:500]
        order.update(status="failed" if error else "success", error=error, updated_at=time.time())
        if error:
            self._failures += 1
            self._error = error
        else:
            self._failures = 0
            self._error = ""

    def _reconcile(self, settings, order):
        result = self._request(settings, order, "POST" if order["status"] == "submitting" and settings["enabled"] else "GET")
        if result is None:
            return
        if result.get("status") == "not_submitted":
            order.update(status="cancelled", updated_at=time.time())
            return
        order.update(status="running", run_id=result.get("run_id"), updated_at=time.time())
        if result.get("status") == "failed":
            self._finish(order, str(result.get("error") or "注册失败")[:500])
        elif result.get("status") == "done":
            account = result.get("account") or {}
            token = str(account.get("access_token") or "")
            if not token:
                # POST deliberately omits credentials; the following GET returns them.
                order["status"] = "validating"
                return
            resolved = account_service.resolve_access_token(token)
            # Token rotation may have occurred before B restarted. Locate the imported account by job id.
            existing = next((item for item in account_service.list_accounts()
                             if item.get("registration_request_id") == order["request_id"]), None)
            if existing:
                resolved = existing["access_token"]
            elif account_service.get_account(resolved) is None:
                account_service.add_account_items([{**account, "registration_request_id": order["request_id"]}])
                resolved = account_service.resolve_access_token(token)
            else:
                updates = {key: value for key, value in account.items()
                           if key in {"email", "refresh_token", "session_token", "id_token", "password", "totp_secret"} and value}
                account_service.update_account(resolved, {**updates, "registration_request_id": order["request_id"]}, quiet=True)
            try:
                refreshed = account_service.refresh_accounts([resolved])
                stored = account_service.get_account(account_service.resolve_access_token(resolved)) or {}
                if not refreshed.get("refreshed") or stored.get("status") != "正常" or int(stored.get("quota") or 0) <= 0:
                    raise RuntimeError("新账号已导入，但尚未验证为可生图账号")
            except Exception:
                order["status"] = "validating"
                if time.time() - float(order["created_at"]) >= settings["account_wait_seconds"]:
                    self._finish(order, "新账号未通过 B 的生图额度验证")
                return
            self._finish(order)

    def _tick(self):
        if not self._storage_ok:
            return
        settings = config.get_registration_settings()
        demand = self._demand()
        with self._lock:
            pending = [item for item in self._orders.values() if item["status"] in {"submitting", "running", "validating"}]
        # Already accepted registrations are reconciled even when automatic creation is paused.
        for order in pending:
            try:
                self._reconcile(settings, order)
            except Exception as exc:
                with self._lock:
                    self._error = validation_diagnostic(exc, settings["api_key"])["error"]
        pool = account_service.image_capacity_snapshot(min_quota=settings["min_ready_quota"], require_upload=True,
                                                       reference_digests=tuple(demand.get("reference_digests") or ()))
        now = time.time()
        with self._lock:
            pending = [item for item in self._orders.values() if item["status"] in {"submitting", "running", "validating"}]
            # 两条补号路径分开算，各自受自己的开关控制：
            #   巡查补号(patrol)：把可用账号数和储备额度补到「最低可用账号数」的目标
            #   按需补号(demand)：只看还有多少张图要生成，够不够额度
            patrol_required = max(
                max(0, settings["min_ready_accounts"] - pool["ready_accounts"]),
                math.ceil(max(
                    0,
                    settings["min_ready_accounts"] * settings["min_ready_quota"] - pool["remaining_total"],
                ) / settings["account_capacity"]),
            )
            demand_required = math.ceil(max(
                0, demand["pending_images"] - pool["remaining_total"],
            ) / settings["account_capacity"])
            required = max(
                patrol_required if settings["patrol_enabled"] else 0,
                demand_required if settings["demand_enabled"] else 0,
            )
            deficit = max(0, required - len(pending))
            probability = settings["success_rate_percent"] / 100
            steady = math.ceil(demand["image_rate"] * settings["registration_seconds"] / (settings["account_capacity"] * probability))
            warmup = math.ceil(required * settings["registration_seconds"] / (probability * settings["warmup_seconds"]))
            concurrency = min(settings["max_concurrency"], required, max(steady, warmup))
            if self._failures >= 3:
                self._backoff_until = now + settings["failure_backoff_seconds"]
                self._failures = 0
            self._state = {"enabled": settings["enabled"], "minimum": settings["min_ready_accounts"],
                "patrol_enabled": settings["patrol_enabled"], "demand_enabled": settings["demand_enabled"],
                "patrol_required": patrol_required, "demand_required": demand_required,
                "ready_accounts": pool["ready_accounts"], "remaining_images": pool["remaining_total"],
                "pending_images": demand["pending_images"], "registration_inflight": len(pending),
                "needed_accounts": deficit, "target_concurrency": concurrency, "updated_at": now}
            if settings["enabled"] and settings["base_url"] and settings["api_key"] and now >= self._backoff_until:
                for _ in range(min(deficit, max(0, concurrency - len(pending)))):
                    request_id = uuid.uuid4().hex
                    self._orders[request_id] = {"request_id": request_id, "base_url": settings["base_url"],
                        "status": "submitting", "created_at": now, "updated_at": now}
            # Bound completed history; active requests are never discarded after a timeout.
            finished = [key for key, order in self._orders.items() if order["status"] in {"success", "failed", "cancelled"}]
            for key in finished[:-100]:
                self._orders.pop(key)
            self._save()


account_supply_service = AccountSupplyService()

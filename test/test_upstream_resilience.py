from __future__ import annotations

import copy
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

os.environ.setdefault("CHATGPT2API_AUTH_KEY", "test-auth")

from services.account_selection_errors import AccountSelectionError
from services.account_service import AccountService
from services.config import (
    DEFAULT_PROXY_RUNTIME,
    DEFAULT_UPSTREAM_RESILIENCE,
    ConfigStore,
    _normalize_upstream_resilience_settings,
    _validate_upstream_resilience_settings,
    config,
)
from services.log_service import log_service
from services.proxy_service import FailoverSession, ProxySettingsStore
from services.storage.json_storage import JSONStorageBackend
from utils.upstream_retry import backoff_delay_seconds, is_retryable_upstream_error


TLS_ERROR = (
    "Failed to perform, curl: (35) TLS connect error: "
    "error:00000000:invalid library (0):OPENSSL_internal:invalid library (0)."
)
PRIMARY = "http://172.17.0.1:4585"
BACKUP = "http://192.168.3.3:4583"


class FakeConfig:
    def __init__(
        self,
        legacy_proxy: str = "",
        runtime: dict[str, object] | None = None,
        resilience: dict[str, object] | None = None,
    ) -> None:
        self.legacy_proxy = legacy_proxy
        self.runtime = runtime if runtime is not None else copy.deepcopy(DEFAULT_PROXY_RUNTIME)
        self.resilience = copy.deepcopy(resilience if resilience is not None else DEFAULT_UPSTREAM_RESILIENCE)

    def get_proxy_settings(self) -> str:
        return self.legacy_proxy

    def get_proxy_runtime_settings(self) -> dict[str, object]:
        return copy.deepcopy(self.runtime)

    def get_upstream_resilience_settings(self) -> dict[str, object]:
        return copy.deepcopy(self.resilience)


def resilience_settings(**overrides: object) -> dict[str, object]:
    settings = copy.deepcopy(DEFAULT_UPSTREAM_RESILIENCE)
    settings.update({"enabled": True, "backup_proxy_url": BACKUP})
    settings.update(overrides)
    return settings


class UpstreamRetryHelperTests(unittest.TestCase):
    def test_retryable_transport_errors(self) -> None:
        for message in (
            "Failed to perform, curl: (5) Could not resolve proxy",
            "Failed to perform, curl: (6) Could not resolve host",
            "Failed to perform, curl: (7) Failed to connect",
            TLS_ERROR,
            "Failed to perform, curl: (52) Empty reply from server",
            "Failed to perform, curl: (56) Connection reset by peer",
            "Failed to perform, curl: (97) proxy handshake error",
        ):
            self.assertTrue(is_retryable_upstream_error(RuntimeError(message)), message)
        self.assertTrue(is_retryable_upstream_error(TLS_ERROR))

    def test_http_errors_are_not_retried(self) -> None:
        for message in (
            "/backend-api/me failed: HTTP 401",
            "/backend-api/me failed: HTTP 403",
            "upstream returned HTTP 429",
            "Failed to perform, curl: (28) Connection timed out",
            "token invalidated (/backend-api/me)",
        ):
            self.assertFalse(is_retryable_upstream_error(RuntimeError(message)), message)

    def test_exponential_backoff_is_capped(self) -> None:
        self.assertEqual(backoff_delay_seconds(0, 1.0, 8.0), 1.0)
        self.assertEqual(backoff_delay_seconds(1, 1.0, 8.0), 2.0)
        self.assertEqual(backoff_delay_seconds(2, 1.0, 8.0), 4.0)
        self.assertEqual(backoff_delay_seconds(3, 1.0, 8.0), 8.0)
        self.assertEqual(backoff_delay_seconds(10, 1.0, 8.0), 8.0)
        self.assertEqual(backoff_delay_seconds(0, 0.5, 2.0), 0.5)
        self.assertEqual(backoff_delay_seconds(2, "bad", "bad"), 4.0)


class ResilienceConfigTests(unittest.TestCase):
    def test_defaults_are_disabled_and_rounded(self) -> None:
        normalized = _normalize_upstream_resilience_settings(None)
        self.assertEqual(normalized, DEFAULT_UPSTREAM_RESILIENCE)
        self.assertFalse(normalized["enabled"])
        self.assertEqual(normalized["retry_attempts"], 2)

    def test_values_are_clamped(self) -> None:
        normalized = _normalize_upstream_resilience_settings({
            "enabled": "yes",
            "retry_attempts": 99,
            "retry_base_delay_secs": 0.1,
            "retry_max_delay_secs": 0.2,
            "backup_proxy_url": "  http://192.168.3.3:4583  ",
            "failover_cooldown_secs": 9999,
        })
        self.assertTrue(normalized["enabled"])
        self.assertEqual(normalized["retry_attempts"], 5)
        self.assertEqual(normalized["retry_base_delay_secs"], 0.5)
        self.assertEqual(normalized["retry_max_delay_secs"], 1.0)
        self.assertEqual(normalized["backup_proxy_url"], "http://192.168.3.3:4583")
        self.assertEqual(normalized["failover_cooldown_secs"], 600)

        negative = _normalize_upstream_resilience_settings({
            "retry_attempts": -3,
            "failover_cooldown_secs": 1,
            "retry_base_delay_secs": "nan",
        })
        self.assertEqual(negative["retry_attempts"], 0)
        self.assertEqual(negative["failover_cooldown_secs"], 10)
        self.assertEqual(negative["retry_base_delay_secs"], 1.0)

    def test_backup_proxy_url_is_validated(self) -> None:
        _validate_upstream_resilience_settings({"backup_proxy_url": ""})
        _validate_upstream_resilience_settings({"backup_proxy_url": "192.168.3.3:4583"})
        _validate_upstream_resilience_settings({"backup_proxy_url": "socks5://proxy.example:1080"})
        with self.assertRaises(ValueError):
            _validate_upstream_resilience_settings({"backup_proxy_url": "ftp://proxy.example:21"})
        with self.assertRaises(ValueError):
            _validate_upstream_resilience_settings({"backup_proxy_url": "http://"})

    def test_config_store_round_trip(self) -> None:
        tmp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(tmp_dir.cleanup)
        path = Path(tmp_dir.name) / "config.json"
        path.write_text(json.dumps({"auth-key": "test-auth"}), encoding="utf-8")
        store = ConfigStore(path)

        public = store.get()
        self.assertIn("upstream_resilience", public)
        self.assertEqual(public["upstream_resilience"], DEFAULT_UPSTREAM_RESILIENCE)

        updated = store.update({"upstream_resilience": {
            "enabled": True,
            "retry_attempts": 3,
            "retry_base_delay_secs": 2,
            "retry_max_delay_secs": 9,
            "backup_proxy_url": BACKUP,
            "failover_cooldown_secs": 120,
        }})
        self.assertTrue(updated["upstream_resilience"]["enabled"])
        self.assertEqual(store.get_upstream_resilience_settings()["backup_proxy_url"], BACKUP)
        self.assertEqual(store.get_upstream_resilience_settings()["failover_cooldown_secs"], 120)

        with self.assertRaises(ValueError):
            store.update({"upstream_resilience": {"backup_proxy_url": "ftp://bad.example:21"}})
        # A rejected update must not persist a broken value.
        self.assertEqual(store.get_upstream_resilience_settings()["backup_proxy_url"], BACKUP)


class ProxyFailoverTests(unittest.TestCase):
    def make_store(self, **settings: object) -> ProxySettingsStore:
        return ProxySettingsStore(FakeConfig(
            legacy_proxy=PRIMARY,
            resilience=resilience_settings(**settings),
        ))

    def test_primary_is_used_until_a_failure_is_reported(self) -> None:
        store = self.make_store()
        profile = store.get_profile()
        self.assertEqual(profile.proxy_url, PRIMARY)
        self.assertEqual(profile.proxy_source, "global")
        self.assertEqual(profile.proxy_route, "primary")
        self.assertTrue(profile.failover_available)
        self.assertFalse(store.get_failover_status()["active"])

    def test_tls_failure_switches_to_backup_until_cooldown_expires(self) -> None:
        clock = {"now": 1000.0}
        store = self.make_store()
        with patch("services.proxy_service.time.time", side_effect=lambda: clock["now"]):
            self.assertTrue(store.report_proxy_failure(PRIMARY, RuntimeError(TLS_ERROR)))
            profile = store.get_profile()
            self.assertEqual(profile.proxy_url, BACKUP)
            self.assertEqual(profile.proxy_route, "backup")
            self.assertEqual(profile.proxy_primary_url, PRIMARY)
            status = store.get_failover_status()
            self.assertTrue(status["active"])
            self.assertEqual(status["activations"], 1)
            self.assertIn("curl: (35)", status["reason"])

            clock["now"] += 61
            self.assertFalse(store.is_failover_active())
            recovered = store.get_profile()
            self.assertEqual(recovered.proxy_url, PRIMARY)
            self.assertEqual(recovered.proxy_route, "primary")

    def test_backup_failure_returns_to_primary(self) -> None:
        store = self.make_store()
        self.assertTrue(store.report_proxy_failure(PRIMARY, RuntimeError(TLS_ERROR)))
        self.assertEqual(store.get_profile().proxy_url, BACKUP)
        self.assertTrue(store.report_proxy_failure(BACKUP, RuntimeError(TLS_ERROR)))
        self.assertEqual(store.get_profile().proxy_url, PRIMARY)
        self.assertFalse(store.get_failover_status()["active"])

    def test_disabled_or_missing_backup_never_fails_over(self) -> None:
        fake = FakeConfig(legacy_proxy=PRIMARY, resilience=resilience_settings(enabled=False))
        store = ProxySettingsStore(fake)
        self.assertFalse(store.report_proxy_failure(PRIMARY, RuntimeError(TLS_ERROR)))
        self.assertEqual(store.get_profile().proxy_url, PRIMARY)
        self.assertFalse(store.get_profile().failover_available)

        fake = FakeConfig(legacy_proxy=PRIMARY, resilience=resilience_settings(backup_proxy_url=""))
        store = ProxySettingsStore(fake)
        self.assertFalse(store.report_proxy_failure(PRIMARY, RuntimeError(TLS_ERROR)))
        self.assertEqual(store.get_profile().proxy_url, PRIMARY)
        self.assertFalse(store.get_profile().failover_available)

    def test_dedicated_account_proxy_and_explicit_proxy_are_not_failed_over(self) -> None:
        store = self.make_store()
        store.report_proxy_failure(PRIMARY, RuntimeError(TLS_ERROR))

        account = {"proxy": "http://dedicated.example:9000", "access_token": "t"}
        profile = store.get_profile(account=account)
        self.assertEqual(profile.proxy_url, "http://dedicated.example:9000")
        self.assertEqual(profile.proxy_source, "account")

        explicit = store.get_profile(proxy="http://explicit.example:8000")
        self.assertEqual(explicit.proxy_url, "http://explicit.example:8000")
        self.assertEqual(explicit.proxy_source, "explicit")
        self.assertFalse(store.report_proxy_failure("http://explicit.example:8000", RuntimeError(TLS_ERROR)))

    def test_runtime_single_proxy_participates_in_failover(self) -> None:
        runtime = copy.deepcopy(DEFAULT_PROXY_RUNTIME)
        runtime.update({"enabled": True, "egress_mode": "single_proxy", "proxy_url": PRIMARY})
        store = ProxySettingsStore(FakeConfig(runtime=runtime, legacy_proxy="", resilience=resilience_settings()))
        self.assertEqual(store.get_profile(upstream=True).proxy_url, PRIMARY)
        self.assertTrue(store.report_proxy_failure(PRIMARY, RuntimeError(TLS_ERROR)))
        self.assertEqual(store.get_profile(upstream=True).proxy_url, BACKUP)

    def test_create_session_returns_failover_session(self) -> None:
        store = self.make_store()
        session = store.create_session(impersonate="chrome110")
        try:
            self.assertIsInstance(session, FailoverSession)
            self.assertEqual(session.active_proxy_url, PRIMARY)
        finally:
            session.close()

        session = store.create_session(impersonate="chrome110", session_class=FakeSession)
        self.assertIsInstance(session, FakeSession)

    def test_failover_session_reports_transport_failures(self) -> None:
        store = self.make_store()
        session = FailoverSession(active_proxy_url=PRIMARY, reporter=store, proxy=PRIMARY, impersonate="chrome110")
        with patch("services.proxy_service.Session.request", side_effect=RuntimeError(TLS_ERROR)):
            with self.assertRaises(RuntimeError):
                session.get("https://chatgpt.com/")
        session.close()
        self.assertTrue(store.is_failover_active())

        with patch("services.proxy_service.Session.request", side_effect=RuntimeError("HTTP 403")):
            session = FailoverSession(active_proxy_url=PRIMARY, reporter=store, proxy=PRIMARY)
            with self.assertRaises(RuntimeError):
                session.get("https://chatgpt.com/")
            session.close()
        # Only transport errors change the route.
        self.assertEqual(store.get_failover_status()["activations"], 1)


class FakeSession:
    def __init__(self, **kwargs: object) -> None:
        self.kwargs = kwargs

    def close(self) -> None:
        pass


class ImageValidationRetryTests(unittest.TestCase):
    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.logs = self.enterContext(patch.object(log_service, "add"))
        self.enterContext(patch("services.account_service.logger.warning"))
        self.enterContext(patch.dict(config.data, {
            "account_scheduling_mode": "sequential",
            "upstream_resilience": resilience_settings(
                retry_attempts=2,
                retry_base_delay_secs=0.5,
                retry_max_delay_secs=2.0,
            ),
        }))
        self.service = AccountService(JSONStorageBackend(Path(tmp.name) / "accounts.json"))
        self.service._save_cumulative_total = lambda: None
        self.service.add_account_items([
            {"access_token": "retry-private-a", "email": "a@example.test", "quota": 25,
             "status": "正常", "upload_remaining": 80},
            {"access_token": "retry-private-b", "email": "b@example.test", "quota": 25,
             "status": "正常", "upload_remaining": 80},
        ])
        self.logs.reset_mock()

    def test_tls_failure_is_retried_with_exponential_backoff(self) -> None:
        calls = {"n": 0}

        def validate(token, event=""):
            calls["n"] += 1
            if calls["n"] == 1:
                raise RuntimeError(TLS_ERROR)
            return self.service.get_account(token)

        self.service.fetch_remote_info = validate
        with patch("time.sleep") as sleep_mock:
            token = self.service.get_available_access_token()
        self.assertEqual(token, "retry-private-a")
        self.assertEqual([call.args[0] for call in sleep_mock.call_args_list], [0.5])
        self.assertEqual(calls["n"], 2)

    def test_retry_exhaustion_then_next_account(self) -> None:
        seen: list[str] = []

        def validate(token, event=""):
            seen.append(token)
            raise RuntimeError(TLS_ERROR)

        self.service.fetch_remote_info = validate
        with patch("time.sleep") as sleep_mock:
            with self.assertRaises(AccountSelectionError) as raised:
                self.service.get_available_access_token()
        self.assertEqual(raised.exception.code, "account_validation_failed")
        self.assertEqual(raised.exception.account_selection["attempted_accounts"], 2)
        self.assertEqual(raised.exception.account_selection["validation_failed"], 2)
        self.assertEqual(seen, ["retry-private-a", "retry-private-a", "retry-private-a",
                                "retry-private-b", "retry-private-b", "retry-private-b"])
        self.assertEqual([call.args[0] for call in sleep_mock.call_args_list], [0.5, 1.0, 0.5, 1.0])
        errors = raised.exception.account_selection["errors"]
        self.assertEqual([error["network_retries"] for error in errors], [2, 2])
        self.assertEqual([error["category"] for error in errors], ["tls", "tls"])
        self.assertFalse(self.service._image_inflight)
        self.assertTrue(all(a["status"] == "正常" and a["quota"] == 25
                            for a in self.service.list_accounts()))
        self.assertNotIn("retry-private", json.dumps([call.args for call in self.logs.call_args_list]))

    def test_http_errors_are_not_retried(self) -> None:
        def validate(token, event=""):
            raise RuntimeError("/backend-api/me failed: HTTP 403")

        self.service.fetch_remote_info = validate
        with patch("time.sleep") as sleep_mock:
            with self.assertRaises(AccountSelectionError) as raised:
                self.service.get_available_access_token()
        sleep_mock.assert_not_called()
        errors = raised.exception.account_selection["errors"]
        self.assertEqual([error["network_retries"] for error in errors], [0, 0])
        self.assertEqual([error["upstream_status"] for error in errors], [403, 403])

    def test_retry_disabled_by_default_keeps_single_attempt(self) -> None:
        self.service.fetch_remote_info = lambda token, event="": (_ for _ in ()).throw(RuntimeError(TLS_ERROR))
        with patch.dict(config.data, {"upstream_resilience": {"enabled": False}}):
            with patch("time.sleep") as sleep_mock:
                with self.assertRaises(AccountSelectionError):
                    self.service.get_available_access_token()
        sleep_mock.assert_not_called()


if __name__ == "__main__":
    unittest.main()

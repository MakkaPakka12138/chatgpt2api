"""Classification and exponential backoff for transient upstream network errors."""
from __future__ import annotations

import re

from utils.upstream_diagnostics import curl_error_code


# curl exit codes that mean the request never reached the HTTP layer.
# 5/6 proxy or DNS resolution, 7 connect, 35 TLS handshake, 52/55/56
# empty reply/connection reset, 97 proxy handshake.
RETRYABLE_CURL_CODES = frozenset({5, 6, 7, 35, 52, 55, 56, 97})

_RETRYABLE_TEXT_MARKERS = (
    "tls connect error",
    "openssl_internal",
    "ssl connect error",
    "connection reset by peer",
    "connection aborted",
    "remote disconnected",
    "proxy connect aborted",
    "could not resolve host",
    "failed to connect",
)


def is_retryable_upstream_error(exc: Exception | str) -> bool:
    """True for transport-level failures where replaying the request is safe.

    HTTP status errors (401/403/429/5xx) are deliberately excluded: they did
    reach the upstream and must be handled by the normal account/error paths.
    """
    if isinstance(exc, Exception):
        if curl_error_code(exc) in RETRYABLE_CURL_CODES:
            return True
        text = str(exc).lower()
    else:
        text = str(exc or "").lower()
        match = re.search(r"curl:\s*\((\d+)\)", text)
        if match and int(match.group(1)) in RETRYABLE_CURL_CODES:
            return True
    return any(marker in text for marker in _RETRYABLE_TEXT_MARKERS)


def backoff_delay_seconds(retry_index: int, base_delay: float = 1.0, max_delay: float = 8.0) -> float:
    """Exponential backoff: base * 2**retry_index, capped at max_delay."""
    try:
        base = max(0.0, float(base_delay))
    except (OverflowError, TypeError, ValueError):
        base = 1.0
    try:
        cap = max(base, float(max_delay))
    except (OverflowError, TypeError, ValueError):
        cap = max(base, 8.0)
    index = max(0, int(retry_index))
    try:
        delay = base * (2 ** index)
    except OverflowError:
        delay = cap
    return round(min(cap, delay), 3)

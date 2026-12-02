from fastapi import APIRouter, Header, HTTPException
from fastapi.concurrency import run_in_threadpool
from pydantic import BaseModel, ConfigDict
from curl_cffi import requests

from api.support import require_admin
from services.account_supply_service import account_supply_service
from services.config import config
from services.registration_settings import public_registration


class RegistrationSettingsRequest(BaseModel):
    model_config = ConfigDict(extra="allow")


def create_router():
    router = APIRouter(prefix="/api/registration")

    @router.get("")
    async def status(authorization: str | None = Header(default=None)):
        require_admin(authorization)
        return {"settings": public_registration(config.get_registration_settings()), "status": account_supply_service.status()}

    @router.post("/settings")
    async def settings(body: RegistrationSettingsRequest, authorization: str | None = Header(default=None)):
        require_admin(authorization)
        changes = body.model_dump()
        # 旧调用方只传 enabled：等价于两个补号开关一起开/关
        if "enabled" in changes and "demand_enabled" not in changes and "patrol_enabled" not in changes:
            changes["demand_enabled"] = changes["enabled"]
            changes["patrol_enabled"] = changes["enabled"]
        current = config.get_registration_settings()
        active = account_supply_service.status().get("registration_inflight", 0)
        if active and str(changes.get("base_url", current["base_url"])).rstrip("/") != current["base_url"]:
            raise HTTPException(409, "仍有注册任务执行中，暂不能切换注册服务地址")
        try:
            await run_in_threadpool(config.update, {"registration": changes})
        except (ValueError, TypeError) as exc:
            raise HTTPException(400, str(exc)) from exc
        account_supply_service.wake()
        return {"settings": public_registration(config.get_registration_settings()), "status": account_supply_service.status()}

    def check_connection():
        settings = config.get_registration_settings()
        if not settings["base_url"] or not settings["api_key"]:
            raise HTTPException(400, "请先保存注册服务地址和服务密钥")
        try:
            with requests.Session(trust_env=False) as session:
                response = session.get(f"{settings['base_url']}/api/integration/status",
                    headers={"Authorization": f"Bearer {settings['api_key']}"}, timeout=15)
            if response.status_code != 200:
                raise HTTPException(502, f"注册服务返回 HTTP {response.status_code}")
            return response.json()
        except HTTPException:
            raise
        except Exception as exc:
            raise HTTPException(502, f"连接注册服务失败：{type(exc).__name__}") from exc

    @router.get("/connection")
    async def connection(authorization: str | None = Header(default=None)):
        require_admin(authorization)
        return await run_in_threadpool(check_connection)

    return router

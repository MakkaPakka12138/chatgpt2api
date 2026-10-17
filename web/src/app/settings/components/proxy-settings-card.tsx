"use client";

import { useState } from "react";
import { Link2, LoaderCircle, PlugZap, RefreshCw, Save } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { testProxy, type ProxyTestResult } from "@/lib/api";

import { useSettingsStore } from "../store";

export function ProxySettingsCard() {
  const [isTesting, setIsTesting] = useState(false);
  const [testResult, setTestResult] = useState<ProxyTestResult | null>(null);
  const [isTestingBackupProxy, setIsTestingBackupProxy] = useState(false);
  const [backupProxyTestResult, setBackupProxyTestResult] = useState<ProxyTestResult | null>(null);
  const config = useSettingsStore((state) => state.config);
  const isLoadingConfig = useSettingsStore((state) => state.isLoadingConfig);
  const isSavingConfig = useSettingsStore((state) => state.isSavingConfig);
  const setProxy = useSettingsStore((state) => state.setProxy);
  const setUpstreamResilienceField = useSettingsStore((state) => state.setUpstreamResilienceField);
  const saveConfig = useSettingsStore((state) => state.saveConfig);

  const proxy = config?.proxy ?? "";
  const resilience = config?.upstream_resilience;

  const handleTest = async () => {
    const candidate = proxy.trim();
    if (!candidate) {
      toast.error("请先填写代理地址");
      return;
    }
    setIsTesting(true);
    setTestResult(null);
    try {
      const data = await testProxy(candidate);
      setTestResult(data.result);
      if (data.result.ok) {
        toast.success(`代理可用（${data.result.latency_ms} ms，HTTP ${data.result.status}）`);
      } else {
        toast.error(`代理不可用：${data.result.error ?? "未知错误"}`);
      }
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "测试代理失败");
    } finally {
      setIsTesting(false);
    }
  };

  const handleTestBackupProxy = async () => {
    const candidate = (resilience?.backup_proxy_url ?? "").trim();
    if (!candidate) {
      toast.error("请先填写备用代理地址");
      return;
    }
    setIsTestingBackupProxy(true);
    setBackupProxyTestResult(null);
    try {
      const data = await testProxy(candidate);
      setBackupProxyTestResult(data.result);
      if (data.result.ok) {
        toast.success(`备用代理可用（${data.result.latency_ms} ms，HTTP ${data.result.status}）`);
      } else {
        toast.error(`备用代理不可用：${data.result.error ?? "未知错误"}`);
      }
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "测试备用代理失败");
    } finally {
      setIsTestingBackupProxy(false);
    }
  };

  return (
    <Card className="rounded-2xl border-white/80 bg-white/90 shadow-sm">
      <CardContent className="space-y-6 p-6">
        <div className="flex flex-col gap-4 lg:flex-row lg:items-start lg:justify-between">
          <div className="flex items-center gap-3">
            <div className="flex size-10 items-center justify-center rounded-xl bg-stone-100">
              <Link2 className="size-5 text-stone-600" />
            </div>
            <div>
              <h2 className="text-lg font-semibold tracking-tight">全局代理</h2>
              <p className="text-sm text-stone-500">为系统中的出站请求配置统一代理，保存后会立即生效。</p>
            </div>
          </div>
          <Badge variant={proxy.trim() ? "success" : "secondary"} className="w-fit rounded-md px-2.5 py-1">
            {proxy.trim() ? "已配置" : "未配置"}
          </Badge>
        </div>

        {isLoadingConfig ? (
          <div className="flex items-center justify-center py-10">
            <LoaderCircle className="size-5 animate-spin text-stone-400" />
          </div>
        ) : (
          <>
            <div className="space-y-2">
              <label className="text-sm font-medium text-stone-700">代理地址</label>
              <Input
                value={proxy}
                onChange={(event) => {
                  setProxy(event.target.value);
                  setTestResult(null);
                }}
                placeholder="http://user:pass@127.0.0.1:7890"
                className="h-11 rounded-xl border-stone-200 bg-white"
              />
              <p className="text-sm text-stone-500">
                留空表示不使用代理。请按完整地址填写，例如 `http://127.0.0.1:7890`、`http://用户名:密码@127.0.0.1:7890` 或 `socks5://127.0.0.1:7890`。
              </p>
            </div>

            {testResult ? (
              <div
                className={`rounded-xl border px-4 py-3 text-sm leading-6 ${
                  testResult.ok
                    ? "border-emerald-200 bg-emerald-50 text-emerald-800"
                    : "border-rose-200 bg-rose-50 text-rose-800"
                }`}
              >
                {testResult.ok
                  ? `代理可用：HTTP ${testResult.status}，用时 ${testResult.latency_ms} ms`
                  : `代理不可用：${testResult.error ?? "未知错误"}（用时 ${testResult.latency_ms} ms）`}
              </div>
            ) : null}

            {resilience ? (
              <div className="space-y-4 rounded-xl border border-stone-200 bg-stone-50 px-4 py-4">
                <div className="flex flex-col gap-2 sm:flex-row sm:items-start sm:justify-between">
                  <div>
                    <div className="flex items-center gap-2 text-sm font-medium text-stone-800">
                      <RefreshCw className="size-4 text-stone-500" />
                      网络重试与备用代理
                    </div>
                    <p className="mt-1 text-xs leading-6 text-stone-500">
                      上游请求遇到 TLS/连接类网络错误时自动重试，主代理失败后在冷却期内改用备用代理。
                    </p>
                  </div>
                  <span
                    className={`w-fit rounded-full px-3 py-1 text-xs ${
                      resilience.enabled ? "bg-emerald-50 text-emerald-700" : "bg-stone-100 text-stone-500"
                    }`}
                  >
                    {resilience.enabled ? "已启用" : "未启用"}
                  </span>
                </div>

                <label className="flex items-center gap-3 rounded-xl border border-stone-200 bg-white px-4 py-3 text-sm text-stone-700">
                  <Checkbox
                    checked={resilience.enabled}
                    onCheckedChange={(checked) => setUpstreamResilienceField("enabled", Boolean(checked))}
                  />
                  启用网络重试与备用代理
                </label>

                <div className="grid gap-4 md:grid-cols-2">
                  <div className="space-y-2 md:col-span-2">
                    <label className="text-sm text-stone-700">备用代理地址</label>
                    <div className="flex gap-2">
                      <Input
                        value={resilience.backup_proxy_url}
                        onChange={(event) => {
                          setUpstreamResilienceField("backup_proxy_url", event.target.value);
                          setBackupProxyTestResult(null);
                        }}
                        placeholder="http://192.168.3.3:4583"
                        className="h-10 rounded-xl border-stone-200 bg-white"
                        disabled={!resilience.enabled}
                      />
                      <Button
                        type="button"
                        variant="outline"
                        className="h-10 shrink-0 rounded-xl border-stone-200 bg-white px-4 text-stone-700"
                        onClick={() => void handleTestBackupProxy()}
                        disabled={isTestingBackupProxy || !resilience.enabled}
                      >
                        {isTestingBackupProxy ? (
                          <LoaderCircle className="size-4 animate-spin" />
                        ) : (
                          <PlugZap className="size-4" />
                        )}
                        测试
                      </Button>
                    </div>
                    <p className="text-xs leading-5 text-stone-500">
                      留空表示不使用备用代理。支持 http/https/socks5/socks5h，例如 `http://192.168.3.3:4583`。
                    </p>
                  </div>

                  <div className="space-y-2">
                    <label className="text-sm text-stone-700">重试次数</label>
                    <Input
                      type="number"
                      min={0}
                      max={5}
                      step={1}
                      value={String(resilience.retry_attempts)}
                      onChange={(event) => setUpstreamResilienceField("retry_attempts", Number(event.target.value))}
                      className="h-10 rounded-xl border-stone-200 bg-white"
                      disabled={!resilience.enabled}
                    />
                    <p className="text-xs text-stone-500">额外重试次数，范围 0-5，默认 2。</p>
                  </div>

                  <div className="space-y-2">
                    <label className="text-sm text-stone-700">基础等待（秒）</label>
                    <Input
                      type="number"
                      min={0.5}
                      max={10}
                      step={0.5}
                      value={String(resilience.retry_base_delay_secs)}
                      onChange={(event) => setUpstreamResilienceField("retry_base_delay_secs", Number(event.target.value))}
                      className="h-10 rounded-xl border-stone-200 bg-white"
                      disabled={!resilience.enabled}
                    />
                    <p className="text-xs text-stone-500">首次重试等待时间，范围 0.5-10 秒，默认 1.0。</p>
                  </div>

                  <div className="space-y-2">
                    <label className="text-sm text-stone-700">最大等待（秒）</label>
                    <Input
                      type="number"
                      min={1}
                      max={60}
                      step={0.5}
                      value={String(resilience.retry_max_delay_secs)}
                      onChange={(event) => setUpstreamResilienceField("retry_max_delay_secs", Number(event.target.value))}
                      className="h-10 rounded-xl border-stone-200 bg-white"
                      disabled={!resilience.enabled}
                    />
                    <p className="text-xs text-stone-500">指数退避的等待上限，范围 1-60 秒，默认 8.0。</p>
                  </div>

                  <div className="space-y-2">
                    <label className="text-sm text-stone-700">切换冷却（秒）</label>
                    <Input
                      type="number"
                      min={10}
                      max={600}
                      step={10}
                      value={String(resilience.failover_cooldown_secs)}
                      onChange={(event) =>
                        setUpstreamResilienceField("failover_cooldown_secs", Number(event.target.value))
                      }
                      className="h-10 rounded-xl border-stone-200 bg-white"
                      disabled={!resilience.enabled}
                    />
                    <p className="text-xs text-stone-500">切换到备用代理后的冷却时间，范围 10-600 秒，默认 60。</p>
                  </div>
                </div>

                {backupProxyTestResult ? (
                  <div
                    className={`rounded-xl border px-4 py-3 text-xs leading-6 ${
                      backupProxyTestResult.ok
                        ? "border-emerald-200 bg-emerald-50 text-emerald-800"
                        : "border-rose-200 bg-rose-50 text-rose-800"
                    }`}
                  >
                    {backupProxyTestResult.ok
                      ? `备用代理可用：HTTP ${backupProxyTestResult.status}，用时 ${backupProxyTestResult.latency_ms} ms`
                      : `备用代理不可用：${backupProxyTestResult.error ?? "未知错误"}（用时 ${backupProxyTestResult.latency_ms} ms）`}
                  </div>
                ) : null}

                <p className="text-xs leading-6 text-stone-500">
                  仅对 TLS/连接类网络错误重试（curl 5/6/7/35/52/55/56/97），等待时间按 基础×2^n 指数增长并受最大值限制；主代理失败后冷却期内改用备用代理，备用代理也失败则回到主代理。
                </p>
              </div>
            ) : null}

            <div className="flex justify-end gap-2">
              <Button
                variant="outline"
                className="h-10 rounded-xl border-stone-200 bg-white px-5 text-stone-700"
                onClick={() => void handleTest()}
                disabled={isTesting || isLoadingConfig}
              >
                {isTesting ? <LoaderCircle className="size-4 animate-spin" /> : <PlugZap className="size-4" />}
                测试代理
              </Button>
              <Button
                className="h-10 rounded-xl bg-stone-950 px-5 text-white hover:bg-stone-800"
                onClick={() => void saveConfig()}
                disabled={isSavingConfig}
              >
                {isSavingConfig ? <LoaderCircle className="size-4 animate-spin" /> : <Save className="size-4" />}
                保存配置
              </Button>
            </div>
          </>
        )}
      </CardContent>
    </Card>
  );
}

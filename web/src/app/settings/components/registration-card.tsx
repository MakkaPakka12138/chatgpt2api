"use client";

import { useEffect, useState } from "react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { httpRequest } from "@/lib/request";

type RegistrationSettings = {
  enabled: boolean;
  demand_enabled: boolean;
  patrol_enabled: boolean;
  base_url: string;
  api_key: string;
  has_api_key?: boolean;
  min_ready_accounts: number;
  min_ready_quota: number;
  max_concurrency: number;
  generation_concurrency: number;
  account_capacity: number;
  registration_seconds: number;
  success_rate_percent: number;
  warmup_seconds: number;
  account_wait_seconds: number;
  failure_backoff_seconds: number;
  want_refresh_token: boolean;
};
type SupplyStatus = {
  patrol_enabled?: boolean;
  demand_enabled?: boolean;
  patrol_required?: number;
  demand_required?: number;
  ready_accounts?: number;
  remaining_images?: number;
  pending_images?: number;
  registration_inflight?: number;
  needed_accounts?: number;
  target_concurrency?: number;
  last_error?: string;
  backoff_until?: number;
  registrations?: Array<{ request_id: string; status: string; error?: string; updated_at: number }>;
};
type Response = { settings: RegistrationSettings; status: SupplyStatus };

const labels: Record<string, string> = {
  submitting: "待提交", running: "注册中", validating: "B 验证中", success: "已入池", failed: "失败", cancelled: "未提交，已取消",
};

export function RegistrationCard() {
  const [settings, setSettings] = useState<RegistrationSettings | null>(null);
  const [status, setStatus] = useState<SupplyStatus>({});
  const [busy, setBusy] = useState(false);
  const [connection, setConnection] = useState("");

  useEffect(() => {
    let active = true;
    void httpRequest<Response>("/api/registration").then(data => {
      if (active) { setSettings(data.settings); setStatus(data.status); }
    }).catch(error => toast.error(error.message));
    const timer = window.setInterval(() => {
      void httpRequest<Response>("/api/registration").then(data => {
        if (active) setStatus(data.status);
      }).catch(() => {});
    }, 5000);
    return () => { active = false; window.clearInterval(timer); };
  }, []);

  const update = <K extends keyof RegistrationSettings>(key: K, value: RegistrationSettings[K]) =>
    setSettings(current => current ? { ...current, [key]: value } : current);
  const save = async () => {
    if (!settings) return;
    setBusy(true);
    try {
      const data = await httpRequest<Response>("/api/registration/settings", { method: "POST", body: settings });
      setSettings(data.settings); setStatus(data.status); setConnection("");
      toast.success("账号储备设置已保存");
    } catch (error) { toast.error(error instanceof Error ? error.message : "保存失败"); }
    finally { setBusy(false); }
  };
  const check = async () => {
    setBusy(true);
    try {
      const result = await httpRequest<{ mail_source: string; active_registrations: number; proxy_source_configured: boolean }>("/api/registration/connection");
      setConnection(`连接正常 · 邮箱来源 ${result.mail_source} · 注册中 ${result.active_registrations} · ${result.proxy_source_configured ? "已配置代理 API" : "未配置代理 API"}`);
    } catch (error) { setConnection(error instanceof Error ? error.message : "连接失败"); }
    finally { setBusy(false); }
  };

  if (!settings) return <p className="p-6 text-sm text-stone-500">正在读取账号储备设置…</p>;
  const numberField = (key: keyof RegistrationSettings, label: string, min: number, max: number) =>
    <label className="space-y-2 text-sm" key={key}><span>{label}</span><Input type="number" min={min} max={max}
      value={String(settings[key])} onChange={event => update(key, Number(event.target.value))} /></label>;

  return <Card className="rounded-2xl border-stone-200 bg-white/90"><CardContent className="space-y-5 p-6">
    <div><h2 className="text-lg font-semibold">账号储备与注册联动</h2><p className="mt-1 text-sm text-stone-500">接收 OpenAI Control 的图片任务，缺号时调度注册服务，验证通过后自动继续生图。</p></div>

    <div className="grid gap-3 md:grid-cols-2">
      <div className="flex items-start justify-between gap-4 rounded-xl border border-stone-200 bg-stone-50 p-4">
        <div className="space-y-1">
          <div className="text-sm font-medium">按需补号</div>
          <p className="text-xs leading-relaxed text-stone-500">使用过程中发现账号额度不够生成待处理图片时，自动注册补号。</p>
        </div>
        <Switch checked={settings.demand_enabled} onCheckedChange={value => update("demand_enabled", value)} />
      </div>
      <div className="flex items-start justify-between gap-4 rounded-xl border border-stone-200 bg-stone-50 p-4">
        <div className="space-y-1">
          <div className="text-sm font-medium">巡查补号</div>
          <p className="text-xs leading-relaxed text-stone-500">日常巡检发现可用账号数低于目标值时，后台补齐到设定数量。</p>
        </div>
        <Switch checked={settings.patrol_enabled} onCheckedChange={value => update("patrol_enabled", value)} />
      </div>
    </div>
    <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
      {[["可用储备", status.ready_accounts], ["剩余额度（张）", status.remaining_images], ["待生成（张）", status.pending_images], ["注册中", status.registration_inflight]].map(([label, value]) =>
        <div key={String(label)} className="rounded-xl bg-stone-50 p-4"><div className="text-xs text-stone-500">{label}</div><div className="mt-1 text-xl font-semibold">{value ?? "—"}</div></div>)}
    </div>
    <div className="grid gap-4 md:grid-cols-2">
      <label className="space-y-2 text-sm"><span>注册服务地址</span><Input value={settings.base_url} placeholder="http://注册服务地址:8765"
        onChange={event => update("base_url", event.target.value)} /></label>
      <label className="space-y-2 text-sm"><span>注册服务密钥</span><Input type="password" autoComplete="new-password" value={settings.api_key}
        placeholder={settings.has_api_key ? "已设置，留空保持" : "与 C 的 REGISTRATION_SERVICE_KEY 一致"}
        onChange={event => update("api_key", event.target.value)} /></label>
      {numberField("min_ready_accounts", "最低可用账号数", 0, 100)}
      {numberField("max_concurrency", "最大注册并发", 1, 20)}
      {numberField("generation_concurrency", "图片请求并发", 1, 16)}
      {numberField("min_ready_quota", "每个储备账号至少剩余张数", 1, 25)}
    </div>
    <details className="rounded-xl border p-4 text-sm"><summary className="cursor-pointer">补号计算参数</summary>
      <div className="mt-4 grid gap-4 md:grid-cols-3">
        {numberField("account_capacity", "新账号预计额度（张）", 1, 1000)}
        {numberField("registration_seconds", "预计注册耗时（秒）", 1, 900)}
        {numberField("success_rate_percent", "预计注册成功率（%）", 1, 100)}
        {numberField("warmup_seconds", "储备补齐目标时间（秒）", 30, 3600)}
        {numberField("account_wait_seconds", "任务等待资源上限（秒）", 30, 7200)}
        {numberField("failure_backoff_seconds", "连续失败后的暂停时间（秒）", 10, 3600)}
      </div>
      <label className="mt-4 flex items-center gap-2"><input type="checkbox" checked={settings.want_refresh_token}
        onChange={event => update("want_refresh_token", event.target.checked)} />注册时额外获取续期凭证（取决于 C 的授权流程）</label>
    </details>
    <div className="text-sm text-stone-500">
      当前预计还需 {status.needed_accounts ?? 0} 个账号，目标注册并发 {status.target_concurrency ?? 0}。
      其中按需补号需要 {status.demand_enabled ? (status.demand_required ?? 0) : "已关闭"} 个、
      巡查补号需要 {status.patrol_enabled ? (status.patrol_required ?? 0) : "已关闭"} 个；两个开关互不影响，保存后立即生效。
    </div>
    {!!status.backoff_until && status.backoff_until > Date.now() / 1000 && <p className="text-sm text-amber-600">连续注册失败，暂停至 {new Date(status.backoff_until * 1000).toLocaleTimeString()}</p>}
    {status.last_error && <p className="break-words text-sm text-rose-600">{status.last_error}</p>}
    {connection && <p className="text-sm text-stone-600">{connection}</p>}
    <div className="flex gap-2"><Button disabled={busy} onClick={() => void save()}>保存设置</Button><Button variant="outline" disabled={busy} onClick={() => void check()}>检查已保存的连接</Button></div>
    {!!status.registrations?.length && <div className="space-y-2 border-t pt-4"><h3 className="text-sm font-medium">最近注册</h3>
      {[...status.registrations].reverse().slice(0, 10).map(item => <div key={item.request_id} className="flex flex-wrap justify-between gap-2 text-xs text-stone-500"><span>{item.request_id.slice(0, 12)} · {labels[item.status] ?? item.status}</span><span className="break-words text-rose-600">{item.error}</span></div>)}
    </div>}
  </CardContent></Card>;
}

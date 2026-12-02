"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import type { ComponentProps } from "react";
import {
  Ban,
  CheckCircle2,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  CircleAlert,
  CircleOff,
  Copy,
  Download,
  ImageIcon,
  Info,
  Link2,
  LoaderCircle,
  LogIn,
  MessageSquare,
  MoreHorizontal,
  Pencil,
  RefreshCw,
  Search,
  Trash2,
  UserRound,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { formatBrowserDateTime, parseServerDate } from "@/lib/date-time";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  deleteAccounts,
  fetchAccounts,
  fetchProxyPool,
  type ProxyPoolState,
  fetchModels,
  fetchRefreshProgress,
  fetchReLoginProgress,
  reLoginAccounts,
  refreshAccounts,
  testProxy,
  updateAccount,
  type Account,
  type AccountRefreshResponse,
  type AccountStatus,
  type Model,
  type RefreshProgressResponse,
} from "@/lib/api";
import { useAuthGuard } from "@/lib/use-auth-guard";
import { cn } from "@/lib/utils";

import { AccountImportDialog } from "./components/account-import-dialog";

const accountStatusOptions: { label: string; value: AccountStatus | "all" }[] = [
  { label: "全部状态", value: "all" },
  { label: "正常", value: "正常" },
  { label: "限流", value: "限流" },
  { label: "异常", value: "异常" },
  { label: "禁用", value: "禁用" },
];

const statusMeta: Record<
  AccountStatus,
  {
    icon: typeof CheckCircle2;
    badge: ComponentProps<typeof Badge>["variant"];
  }
> = {
  正常: { icon: CheckCircle2, badge: "success" },
  限流: { icon: CircleAlert, badge: "warning" },
  异常: { icon: CircleOff, badge: "danger" },
  禁用: { icon: Ban, badge: "secondary" },
};

const accountMetrics = [
  { key: "active", label: "正常", color: "text-emerald-600" },
  { key: "limited", label: "限流", color: "text-amber-600" },
  { key: "abnormal", label: "异常", color: "text-rose-500" },
  { key: "disabled", label: "禁用", color: "text-stone-500" },
] as const;

function getConversationLimits(account: Account) {
  return (account.limits_progress ?? []).flatMap((limit) => {
    const feature = typeof limit?.feature_name === "string" ? limit.feature_name.trim() : "";
    // Only identify chat/model limits; image and other tool budgets are separate pools.
    const isConversation = feature.toLowerCase() === "reason"
      || /^(?:(?:chat|text|message|conversation)(?:[-_]|s?$)|(?:chatgpt|gpt|o[1-9])(?:[-_\d]|$))/i.test(feature);
    const isTool = /image|dall[-_]?e|upload|file|research|audio|tts|voice|video|sora/i.test(feature);
    if (!isConversation || isTool) return [];

    const resetAt = parseServerDate(limit.reset_after);
    const expired = resetAt !== null && resetAt.getTime() <= Date.now();
    const remaining = !expired && typeof limit.remaining === "number" && Number.isFinite(limit.remaining) && limit.remaining >= 0
      ? limit.remaining : null;
    const label = feature.toLowerCase() === "reason" ? "思考对话" : feature;
    return [{ feature, label, remaining, resetAfter: limit.reset_after, expired }];
  });
}

function ConversationQuota({ account }: { account: Account }) {
  const limits = getConversationLimits(account);
  const first = limits.find((limit) => limit.remaining !== null && limit.remaining > 0)
    ?? limits.find((limit) => limit.remaining !== null)
    ?? limits[0];
  if (!first) {
    return (
      <div className="space-y-1 text-xs">
        <div className="font-medium text-stone-500">未知</div>
        <div className="text-[11px] text-stone-400">暂无可识别的对话次数</div>
      </div>
    );
  }

  return (
    <div className="space-y-1 text-xs">
      <div className={cn("font-semibold tabular-nums", first.remaining === 0 ? "text-amber-600" : first.remaining === null ? "text-stone-500" : "text-emerald-600")}>
        {first.expired ? "待刷新" : first.remaining === null ? "未知" : first.remaining + " 次"}
      </div>
      <div className="max-w-40 truncate text-[11px] text-stone-500" title={first.feature}>{first.label}</div>
      {first.resetAfter && !first.expired ? (
        <div className="text-[11px] text-stone-400" title={formatRestoreAt(first.resetAfter).absolute}>
          {formatRestoreAt(first.resetAfter).relative}
        </div>
      ) : null}
      {limits.length > 1 ? (
        <Popover>
          <PopoverTrigger asChild>
            <button type="button" className="pool-text-action inline-flex items-center gap-1 text-[11px]" aria-label="查看全部对话额度">
              另 {limits.length - 1} 项额度<ChevronDown className="size-3" />
            </button>
          </PopoverTrigger>
          <PopoverContent align="start" className="pool-popover w-80 p-4">
            <div className="mb-3 text-sm font-semibold">对话可用次数</div>
            <div className="max-h-72 space-y-3 overflow-y-auto">
              {limits.map((limit, index) => (
                <div key={limit.feature + index} className="space-y-1 text-xs">
                  <div className="flex items-start justify-between gap-4">
                    <span className="min-w-0 break-all text-stone-600" title={limit.feature}>{limit.label}</span>
                    <span className="shrink-0 font-semibold tabular-nums">
                      {limit.expired ? "待刷新" : limit.remaining === null ? "未知" : limit.remaining + " 次"}
                    </span>
                  </div>
                  {limit.resetAfter ? <div className="text-[11px] text-stone-500" title={formatRestoreAt(limit.resetAfter).absolute}>{formatRestoreAt(limit.resetAfter).relative}</div> : null}
                </div>
              ))}
            </div>
          </PopoverContent>
        </Popover>
      ) : null}
    </div>
  );
}

function formatCompact(value: number) {
  if (value >= 1000) {
    return `${(value / 1000).toFixed(1)}k`;
  }
  return String(value);
}

function formatQuota(account: Account) {
  return String(Math.max(0, account.quota));
}

function formatRestoreAt(value?: string | null) {
  if (!value) {
    return { absolute: "—", relative: "" };
  }

  const date = parseServerDate(value);
  if (!date) {
    return { absolute: value, relative: "" };
  }

  const diffMs = Math.max(0, date.getTime() - Date.now());
  const minutes = Math.ceil(diffMs / 60000);
  const hours = Math.floor(minutes / 60);
  const days = Math.floor(hours / 24);
  const duration = days > 0 ? `${days}天${hours % 24 ? `${hours % 24}小时` : ""}`
    : hours > 0 ? `${hours}小时${minutes % 60 ? `${minutes % 60}分` : ""}` : `${minutes}分钟`;
  const relative = diffMs > 0 ? `${duration}后恢复` : "待刷新";

  const pad = (num: number) => String(num).padStart(2, "0");
  const absolute = `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(
    date.getHours(),
  )}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;

  return { absolute, relative };
}

function formatQuotaSummary(accounts: Account[]) {
  const availableAccounts = accounts.filter((account) => account.status === "正常");
  return formatCompact(availableAccounts.reduce((sum, account) => sum + Math.max(0, account.quota), 0));
}

function maskToken(token?: string) {
  if (!token) return "—";
  if (token.length <= 12) return token;
  return `${token.slice(0, 6)}…${token.slice(-4)}`;
}

function downloadTokens(accounts: Account[]) {
  const content = `${accounts.map((account) => account.access_token).join("\n")}\n`;
  const blob = new Blob([content], { type: "text/plain;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = `accounts-${Date.now()}.txt`;
  link.click();
  URL.revokeObjectURL(url);
}

function displayAccountType(account: Account) {
  return account.type || "Free";
}

function displayAccountSource(account: Account) {
  const source = String(account.source_type || "").trim().toLowerCase();
  if (!source) {
    return "web";
  }
  if (source === "web") {
    return "web";
  }
  return source;
}

function AccountsPageContent() {
  const didLoadRef = useRef(false);
  const [accounts, setAccounts] = useState<Account[]>([]);
  const [availableModels, setAvailableModels] = useState<Model[]>([]);
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const [query, setQuery] = useState("");
  const [typeFilter, setTypeFilter] = useState("all");
  const [statusFilter, setStatusFilter] = useState<AccountStatus | "all">("all");
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState("10");
  const [editingAccount, setEditingAccount] = useState<Account | null>(null);
  const [detailToken, setDetailToken] = useState<string | null>(null);
  const [actionsOpen, setActionsOpen] = useState(false);
  const [editStatus, setEditStatus] = useState<AccountStatus>("正常");
  const [editProxy, setEditProxy] = useState("");
  const [editProxyChoice, setEditProxyChoice] = useState("auto");
  const [proxyPool, setProxyPool] = useState<ProxyPoolState | null>(null);
  const [isTestingProxy, setIsTestingProxy] = useState(false);
  const [isLoading, setIsLoading] = useState(true);
  const [isLoadingModels, setIsLoadingModels] = useState(true);
  const [isRefreshing, setIsRefreshing] = useState(false);
  const [refreshingTokens, setRefreshingTokens] = useState<Set<string>>(new Set());
  const [isDeleting, setIsDeleting] = useState(false);
  const [isUpdating, setIsUpdating] = useState(false);
  const [isRelogining, setIsRelogining] = useState(false);
  const [progress, setProgress] = useState<{
    visible: boolean;
    current: number;
    total: number;
    message: string;
    email: string;
  }>({
    visible: false,
    current: 0,
    total: 0,
    message: "",
    email: "",
  });
  const progressRef = useRef<ReturnType<typeof setInterval> | null>(null);
  const [refreshSummary, setRefreshSummary] = useState<Record<string, number | string> | null>(null);

  const loadAccounts = async (silent = false) => {
    if (!silent) {
      setIsLoading(true);
    }
    try {
      const data = await fetchAccounts();
      setAccounts(data.items);
      setSelectedIds((prev) => prev.filter((id) => data.items.some((item) => item.access_token === id)));
    } catch (error) {
      const message = error instanceof Error ? error.message : "加载账户失败";
      toast.error(message);
    } finally {
      if (!silent) {
        setIsLoading(false);
      }
    }
  };

  const loadModels = async () => {
    setIsLoadingModels(true);
    try {
      const data = await fetchModels();
      setAvailableModels(Array.isArray(data.data) ? data.data : []);
    } catch (error) {
      const message = error instanceof Error ? error.message : "加载模型列表失败";
      toast.error(message);
    } finally {
      setIsLoadingModels(false);
    }
  };

  useEffect(() => {
    if (didLoadRef.current) {
      return;
    }
    didLoadRef.current = true;
    void loadAccounts();
    void loadModels();
    void fetchProxyPool().then(setProxyPool).catch(() => {});

    // 清理进度条定时器
    return () => {
      if (progressRef.current) clearInterval(progressRef.current);
    };
  }, []);

  useEffect(() => {
    const timer = window.setInterval(() => {
      void fetchAccounts().then(data => setAccounts(data.items)).catch(() => {});
    }, 15000);
    return () => window.clearInterval(timer);
  }, []);

  const filteredAccounts = useMemo(() => {
    const normalizedQuery = query.trim().toLowerCase();
    return accounts.filter((account) => {
      const searchMatched =
        normalizedQuery.length === 0 || (account.email ?? "").toLowerCase().includes(normalizedQuery);
      const typeMatched = typeFilter === "all" || displayAccountType(account) === typeFilter;
      const statusMatched = statusFilter === "all" || account.status === statusFilter;
      return searchMatched && typeMatched && statusMatched;
    });
  }, [accounts, query, statusFilter, typeFilter]);

  const pageCount = Math.max(1, Math.ceil(filteredAccounts.length / Number(pageSize)));
  const safePage = Math.min(page, pageCount);
  const startIndex = (safePage - 1) * Number(pageSize);
  const currentRows = filteredAccounts.slice(startIndex, startIndex + Number(pageSize));
  const allCurrentSelected =
    currentRows.length > 0 && currentRows.every((row) => selectedIds.includes(row.access_token));

  const summary = useMemo(() => {
    const total = accounts.length;
    const active = accounts.filter((item) => item.status === "正常").length;
    const limited = accounts.filter((item) => item.status === "限流").length;
    const abnormal = accounts.filter((item) => item.status === "异常").length;
    const disabled = accounts.filter((item) => item.status === "禁用").length;
    const quota = formatQuotaSummary(accounts);

    return { total, active, limited, abnormal, disabled, quota };
  }, [accounts]);

  const overview = refreshSummary ?? summary;
  const detailAccount = accounts.find((account) => account.access_token === detailToken);
  const conversationReportedCount = useMemo(
    () => accounts.filter((account) => getConversationLimits(account).some((limit) => limit.remaining !== null)).length,
    [accounts],
  );

  const accountTypeOptions = useMemo(
    () => [
      { label: "全部类型", value: "all" },
      ...Array.from(new Set(accounts.map(displayAccountType))).map((type) => ({ label: type, value: type })),
    ],
    [accounts],
  );

  const selectedTokens = useMemo(() => {
    const selectedSet = new Set(selectedIds);
    return accounts.filter((item) => selectedSet.has(item.access_token)).map((item) => item.access_token);
  }, [accounts, selectedIds]);

  const abnormalTokens = useMemo(() => {
    return accounts.filter((item) => item.status === "异常").map((item) => item.access_token);
  }, [accounts]);

  const paginationItems = useMemo(() => {
    const items: (number | "...")[] = [];
    const start = Math.max(1, safePage - 1);
    const end = Math.min(pageCount, safePage + 1);

    if (start > 1) items.push(1);
    if (start > 2) items.push("...");
    for (let current = start; current <= end; current += 1) items.push(current);
    if (end < pageCount - 1) items.push("...");
    if (end < pageCount) items.push(pageCount);

    return items;
  }, [pageCount, safePage]);

  const handleDeleteTokens = async (tokens: string[]) => {
    if (tokens.length === 0) {
      toast.error("请先选择要删除的账户");
      return;
    }

    setIsDeleting(true);
    try {
      const data = await deleteAccounts(tokens);
      setAccounts(data.items);
      setSelectedIds((prev) => prev.filter((id) => data.items.some((item) => item.access_token === id)));
      toast.success(`删除 ${data.removed ?? 0} 个账户`);
    } catch (error) {
      const message = error instanceof Error ? error.message : "删除账户失败";
      toast.error(message);
    } finally {
      setIsDeleting(false);
    }
  };

  const handleRefreshAccounts = async (accessTokens: string[]) => {
    if (accessTokens.length === 0) {
      toast.error("没有需要刷新的账户");
      return;
    }

    if (accessTokens.length === 1) {
      setRefreshingTokens((prev) => new Set([...prev, accessTokens[0]]));
      try {
        const { progress_id } = await refreshAccounts(accessTokens);
        // 单账号：轮询等待完成
        await pollRefreshProgress(progress_id, (progress) => {
          if (progress.done && progress.result) {
            setAccounts(progress.result.items);
            setSelectedIds((prev) => prev.filter((id) => progress.result!.items.some((item) => item.access_token === id)));
          }
        });
      } catch (error) {
        const message = error instanceof Error ? error.message : "刷新账户失败";
        toast.error(message);
      } finally {
        setRefreshingTokens((prev) => {
          const next = new Set(prev);
          next.delete(accessTokens[0]);
          return next;
        });
      }
      return;
    }

    setIsRefreshing(true);

    // 计算非选中账号的基数（统计卡片联动用）
    const selectedTokenSet = new Set(accessTokens);
    const baseAccountsList = accounts.filter((a) => !selectedTokenSet.has(a.access_token));
    const baseActive = baseAccountsList.filter((a) => a.status === "正常").length;
    const baseLimited = baseAccountsList.filter((a) => a.status === "限流").length;
    const baseAbnormal = baseAccountsList.filter((a) => a.status === "异常").length;
    const baseDisabled = baseAccountsList.filter((a) => a.status === "禁用").length;
    const baseNormalAccounts = baseAccountsList.filter((a) => a.status === "正常");
    const baseQuotaNum = baseNormalAccounts.reduce((s, a) => s + Math.max(0, a.quota), 0);

    // 显示进度条（只显示当前任务，不含分类统计）
    const total = accessTokens.length;
    setProgress({
      visible: true,
      current: 0,
      total,
      message: "正在刷新账号信息...",
      email: "",
    });

    try {
      const { progress_id } = await refreshAccounts(accessTokens);

      // 轮询进度到完成
      const data = await new Promise<AccountRefreshResponse>((resolve, reject) => {
        const pollTimer = setInterval(async () => {
          try {
            const p = await fetchRefreshProgress(progress_id);
            if (p.done) {
              clearInterval(pollTimer);
              if (p.error) {
                reject(new Error(p.error));
                return;
              }
              if (!p.result) {
                reject(new Error("刷新结果为空"));
                return;
              }
              // 更新最终进度显示
              setProgress((prev) => ({
                ...prev,
                current: prev.total,
                message: "刷新完成",
              }));
              // 清除联动统计
              setRefreshSummary(null);
              resolve(p.result);
            } else {
              // 实时更新进度
              setProgress((prev) => ({
                ...prev,
                current: p.processed,
              }));
              // 实时更新统计卡片：基数 + 已刷新的累加结果
              const runningActive = baseActive + ((p.status_counts?.["正常"]) ?? 0);
              const runningLimited = baseLimited + ((p.status_counts?.["限流"]) ?? 0);
              const runningAbnormal = baseAbnormal + ((p.status_counts?.["异常"]) ?? 0);
              const runningDisabled = baseDisabled + ((p.status_counts?.["禁用"]) ?? 0);
              setRefreshSummary({
                total: accounts.length,
                active: runningActive,
                limited: runningLimited,
                abnormal: runningAbnormal,
                disabled: runningDisabled,
                quota: formatCompact(baseQuotaNum + (p.total_quota ?? 0)),
              });
            }
          } catch (err) {
            clearInterval(pollTimer);
            reject(err);
          }
        }, 300);
      });

      // 刷新完成，更新数据
      setAccounts(data.items);
      setSelectedIds((prev) => prev.filter((id) => data.items.some((item) => item.access_token === id)));

      const relogined = data.relogined ?? 0;

      // 显示重新登录进度
      if (relogined > 0) {
        setProgress({
          visible: true,
          current: 0,
          total: relogined,
          message: `正在尝试对 ${relogined} 个账号进行移除异常状态`,
          email: "",
        });
        // 模拟重新登录进度
        let reCount = 0;
        await new Promise<void>((resolve) => {
          const timer = setInterval(() => {
            reCount += 1;
            if (reCount >= relogined) {
              clearInterval(timer);
              setProgress({
                visible: true,
                current: relogined,
                total: relogined,
                message: "移除异常状态完成",
                email: "",
              });
              setTimeout(() => setProgress({ visible: false, current: 0, total: 0, message: "", email: "" }), 800);
              resolve();
            } else {
              setProgress((prev) => ({ ...prev, current: reCount }));
            }
          }, 150);
          setTimeout(resolve, 2000);
        });
      } else {
        setProgress({
          visible: true,
          current: total,
          total,
          message: "刷新完成",
          email: "",
        });
        setTimeout(() => setProgress({ visible: false, current: 0, total: 0, message: "", email: "" }), 800);
      }

      if ((data.errors ?? []).length > 0) {
        const firstError = data.errors?.[0]?.error;
        toast.error(
          `刷新成功 ${data.refreshed} 个，失败 ${(data.errors ?? []).length} 个${firstError ? `，首个错误：${firstError}` : ""}`,
        );
      } else {
        toast.success(`刷新成功 ${data.refreshed} 个账户${relogined > 0 ? `，已触发 ${relogined} 个账号重新登录` : ""}`);
      }
    } catch (error) {
      setProgress({ visible: false, current: 0, total: 0, message: "", email: "" });
      setRefreshSummary(null);
      const message = error instanceof Error ? error.message : "刷新账户失败";
      toast.error(message);
    } finally {
      setIsRefreshing(false);
    }
  };

  const pollRefreshProgress = async (
    progressId: string,
    onUpdate: (p: RefreshProgressResponse) => void,
  ): Promise<void> => {
    return new Promise<void>((resolve, reject) => {
      const timer = setInterval(async () => {
        try {
          const p = await fetchRefreshProgress(progressId);
          if (p.done) {
            clearInterval(timer);
            if (p.error) {
              reject(new Error(p.error));
            } else {
              onUpdate(p);
              resolve();
            }
          }
        } catch (err) {
          clearInterval(timer);
          reject(err);
        }
      }, 500);
    });
  };

  const handleReLogin = async (accessTokens: string[]) => {
    if (accessTokens.length === 0) {
      toast.error("请先选择要恢复的账户");
      return;
    }

    // 只处理异常账号，过滤非异常账号
    const abnormalTokens = accessTokens.filter((token) => {
      const account = accounts.find((a) => a.access_token === token);
      return account?.status === "异常";
    });

    if (abnormalTokens.length === 0) {
      toast.error("选中账号中没有异常账号");
      return;
    }

    if (abnormalTokens.length < accessTokens.length) {
      toast.info(`已过滤 ${accessTokens.length - abnormalTokens.length} 个非异常账号`);
    }

    setIsRelogining(true);

    // 计算非选中账号的基数（统计卡片联动用）
    const selectedTokenSet = new Set(abnormalTokens);
    const baseAccountsList = accounts.filter((a) => !selectedTokenSet.has(a.access_token));
    const baseActive = baseAccountsList.filter((a) => a.status === "正常").length;
    const baseLimited = baseAccountsList.filter((a) => a.status === "限流").length;
    const baseAbnormal = baseAccountsList.filter((a) => a.status === "异常").length;
    const baseDisabled = baseAccountsList.filter((a) => a.status === "禁用").length;

    // 显示进度条（真实进度）
    const total = abnormalTokens.length;
    setProgress({ visible: true, current: 0, total, message: "正在尝试恢复异常账号...", email: "" });

    try {
      const { progress_id } = await reLoginAccounts(abnormalTokens);

      // 轮询进度到完成
      await new Promise<void>((resolve, reject) => {
        const pollTimer = setInterval(async () => {
          try {
            const p = await fetchReLoginProgress(progress_id);
            if (p.done) {
              clearInterval(pollTimer);
              if (p.error) {
                reject(new Error(p.error));
                return;
              }
              setProgress((prev) => ({ ...prev, current: prev.total, message: "恢复流程已完成" }));
              setRefreshSummary(null);
              resolve();
            } else {
              // 实时更新进度
              const results = p.results ?? [];
              // 找到最新一条有错误的结果
              const lastErrorResult = [...results].reverse().find((r) => r.error);
              const emailHint = lastErrorResult
                ? `失败: ${lastErrorResult.token} ${lastErrorResult.error ?? ""}`
                : `已处理 ${p.processed}/${p.total}`;
              setProgress((prev) => ({
                ...prev,
                current: p.processed,
                email: emailHint,
                message: "正在尝试恢复异常账号...",
              }));

              // 实时更新统计卡片：基数 + 已处理的恢复结果
              let runningActive = baseActive;
              let runningAbnormal = baseAbnormal;
              let runningDisabled = baseDisabled;
              for (const r of results) {
                if (r.status === "成功") {
                  runningActive += 1;
                  runningAbnormal -= 1;
                } else if (r.status === "禁用") {
                  runningDisabled += 1;
                  runningAbnormal -= 1;
                }
                // "异常"或"跳过"：保持异常状态不变
              }
              setRefreshSummary({
                total: accounts.length,
                active: runningActive,
                limited: baseLimited,
                abnormal: runningAbnormal,
                disabled: runningDisabled,
                quota: summary.quota,
              });
            }
          } catch (err) {
            clearInterval(pollTimer);
            reject(err);
          }
        }, 300);
      });

      // 等待后台线程完成，再拉取最新数据
      await new Promise<void>((resolve) => setTimeout(resolve, 500));
      try {
        const freshData = await fetchAccounts();
        setAccounts(freshData.items);
        setSelectedIds((prev) => prev.filter((id) => freshData.items.some((item) => item.access_token === id)));
      } catch { /* 静默失败 */ }

      setProgress({
        visible: true,
        current: total,
        total,
        message: "恢复完成",
        email: "",
      });
      setTimeout(() => setProgress({ visible: false, current: 0, total: 0, message: "", email: "" }), 800);

      toast.success(`恢复流程已全部完成`);
    } catch (error) {
      setProgress({ visible: false, current: 0, total: 0, message: "", email: "" });
      setRefreshSummary(null);
      const message = error instanceof Error ? error.message : "重新登录失败";
      toast.error(message);
    } finally {
      setIsRelogining(false);
    }
  };

  const openEditDialog = (account: Account) => {
    setEditingAccount(account);
    setEditStatus(account.status);
    setEditProxy(account.proxy ?? "");
    setEditProxyChoice(account.proxy_assignment?.choice ?? (account.proxy ? "legacy" : "auto"));
    void fetchProxyPool().then(setProxyPool).catch(() => {});
  };

  const handleTestAccountProxy = async () => {
    const candidate = editProxy.trim();
    if (!candidate) {
      toast.error("请先填写代理地址");
      return;
    }
    setIsTestingProxy(true);
    try {
      const data = await testProxy(candidate);
      data.result.ok
        ? toast.success(`代理可用（${data.result.latency_ms} ms，HTTP ${data.result.status}）`)
        : toast.error(`代理不可用：${data.result.error ?? "未知错误"}`);
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "测试代理失败");
    } finally {
      setIsTestingProxy(false);
    }
  };

  const handleUpdateAccount = async () => {
    if (!editingAccount) {
      return;
    }

    setIsUpdating(true);
    try {
      const data = await updateAccount(editingAccount.access_token, {
        status: editStatus,
        proxy: editProxyChoice === "legacy" ? editProxy.trim() : "",
        proxy_pool_choice: editProxyChoice,
      });
      setAccounts(data.items);
      setSelectedIds((prev) => prev.filter((id) => data.items.some((item) => item.access_token === id)));
      setEditingAccount(null);
      toast.success("账号信息已更新");
    } catch (error) {
      const message = error instanceof Error ? error.message : "更新账号失败";
      toast.error(message);
    } finally {
      setIsUpdating(false);
    }
  };

  const toggleSelectAll = (checked: boolean) => {
    if (checked) {
      setSelectedIds((prev) => Array.from(new Set([...prev, ...currentRows.map((item) => item.access_token)])));
      return;
    }
    setSelectedIds((prev) => prev.filter((id) => !currentRows.some((row) => row.access_token === id)));
  };

  return (
    <div className="accounts-workspace space-y-5">
      <section className="pool-heading flex flex-col gap-4 lg:flex-row lg:items-center lg:justify-between">
        <div className="space-y-1">
          <div className="text-[10px] font-semibold tracking-[0.2em] text-stone-400 uppercase">
            Account Pool
          </div>
          <h1 className="text-2xl font-semibold tracking-tight text-stone-900">号池管理</h1>
          <p className="text-sm text-stone-500">集中查看账户状态与模型可用次数</p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Button
            variant="outline"
            className="pool-action h-10 rounded-xl px-4"
            onClick={() => void handleRefreshAccounts(accounts.map((item) => item.access_token))}
            disabled={isLoading || isRefreshing || isDeleting || accounts.length === 0}
          >
            <RefreshCw className={cn("size-4", isRefreshing ? "animate-spin" : "")} />
            刷新全部额度
          </Button>
          <AccountImportDialog
            disabled={isLoading || isRefreshing || isDeleting}
            onImported={(items) => {
              setAccounts(items);
              setSelectedIds([]);
              setPage(1);
            }}
          />
          <Popover open={actionsOpen} onOpenChange={setActionsOpen}>
            <PopoverTrigger asChild>
              <Button variant="outline" size="icon" className="pool-action size-10 rounded-xl" aria-label="更多账户操作" title="更多操作">
                <MoreHorizontal className="size-4" />
              </Button>
            </PopoverTrigger>
            <PopoverContent align="end" className="pool-popover w-52 space-y-1 p-1.5">
              <Button variant="ghost" className="h-9 w-full justify-start rounded-lg text-stone-600"
                disabled={isLoading || isRefreshing || isDeleting}
                onClick={() => { setActionsOpen(false); void loadAccounts(); }}>
                <RefreshCw className={cn("size-4", isLoading ? "animate-spin" : "")} />刷新账户列表
              </Button>
              <Button variant="ghost" className="h-9 w-full justify-start rounded-lg text-stone-600"
                disabled={accounts.length === 0}
                onClick={() => { setActionsOpen(false); downloadTokens(accounts); }}>
                <Download className="size-4" />导出全部 Token
              </Button>
              <div className="my-1 border-t border-stone-100" />
              <Button variant="ghost" className="h-9 w-full justify-start rounded-lg text-rose-500"
                disabled={abnormalTokens.length === 0 || isDeleting}
                onClick={() => { setActionsOpen(false); void handleDeleteTokens(abnormalTokens); }}>
                <Trash2 className="size-4" />移除异常账号
              </Button>
            </PopoverContent>
          </Popover>
        </div>
      </section>

      {/* 进度条 */}
      {progress.visible && (
        <div className="overflow-hidden rounded-2xl border border-stone-200 bg-white/90 shadow-sm">
          <div className="px-4 py-3">
            <div className="flex items-center justify-between text-sm">
              <span className="text-stone-600">
                {progress.message}
                {progress.email && <span className="ml-1 font-medium text-stone-700">{progress.email}</span>}
              </span>
              <span className="font-medium text-stone-700">
                {progress.current}/{progress.total}
              </span>
            </div>
            <div className="mt-2 h-2 w-full overflow-hidden rounded-full bg-stone-100">
              <div
                className="h-full rounded-full bg-gradient-to-r from-amber-400 to-orange-500 transition-all duration-300 ease-out"
                style={{ width: `${progress.total > 0 ? (progress.current / progress.total) * 100 : 0}%` }}
              />
            </div>
          </div>
        </div>
      )}

      <Dialog open={Boolean(editingAccount)} onOpenChange={(open) => (!open ? setEditingAccount(null) : null)}>
        <DialogContent showCloseButton={false} className="rounded-2xl p-6">
          <DialogHeader className="gap-2">
            <DialogTitle>编辑账户</DialogTitle>
            <DialogDescription className="text-sm leading-6">
              手动修改账号状态和专属代理。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="space-y-2">
              <label className="text-sm font-medium text-stone-700">状态</label>
              <Select value={editStatus} onValueChange={(value) => setEditStatus(value as AccountStatus)}>
                <SelectTrigger className="h-11 rounded-xl border-stone-200 bg-white">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {accountStatusOptions
                    .filter((option) => option.value !== "all")
                    .map((option) => (
                      <SelectItem key={option.value} value={option.value}>
                        {option.label}
                      </SelectItem>
                    ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-2">
              <label className="text-sm font-medium text-stone-700">账号代理</label>
              <Select value={editProxyChoice} onValueChange={setEditProxyChoice}>
                <SelectTrigger className="h-11 rounded-xl"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="auto">自动分配（没有可用代理时用统一代理）</SelectItem>
                  <SelectItem value="global">使用统一代理</SelectItem>
                  <SelectItem value="legacy">手动填写专属代理</SelectItem>
                  {(proxyPool?.items ?? []).map(node => <SelectItem key={node.id} value={node.id} disabled={!node.enabled || node.status !== "healthy"}>
                    {node.name} · {node.exit_ip || "待检测"}{node.status !== "healthy" ? "（暂不可选）" : ""}
                  </SelectItem>)}
                </SelectContent>
              </Select>
              <p className="text-xs text-stone-500">{proxyPool?.enabled ? "代理池已开启，故障时整批账号会自动迁移。" : "代理池未开启，池内分配暂不生效，使用原有代理设置。"}</p>
              {editProxyChoice === "legacy" && <div className="flex flex-col gap-2 sm:flex-row">
                <Input
                  value={editProxy}
                  onChange={(event) => setEditProxy(event.target.value)}
                  placeholder="留空走全局代理，例如 http://127.0.0.1:7890"
                  className="h-11 rounded-xl border-stone-200 bg-white"
                />
                <Button
                  variant="outline"
                  className="h-11 rounded-xl border-stone-200 bg-white px-4 text-stone-700 sm:w-24"
                  onClick={() => void handleTestAccountProxy()}
                  disabled={isTestingProxy}
                >
                  {isTestingProxy ? <LoaderCircle className="size-4 animate-spin" /> : <Link2 className="size-4" />}
                  测试
                </Button>
              </div>}
            </div>
          </div>
          <DialogFooter className="pt-2">
            <Button
              variant="secondary"
              className="h-10 rounded-xl bg-stone-100 px-5 text-stone-700 hover:bg-stone-200"
              onClick={() => setEditingAccount(null)}
              disabled={isUpdating}
            >
              取消
            </Button>
            <Button
              className="h-10 rounded-xl bg-stone-950 px-5 text-white hover:bg-stone-800"
              onClick={() => void handleUpdateAccount()}
              disabled={isUpdating}
            >
              {isUpdating ? <LoaderCircle className="size-4 animate-spin" /> : null}
              保存修改
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={Boolean(detailAccount)} onOpenChange={(open) => { if (!open) setDetailToken(null); }}>
        <DialogContent className="pool-account-detail max-h-[85vh] overflow-y-auto rounded-2xl">
          <DialogHeader>
            <DialogTitle>账户详情</DialogTitle>
            <DialogDescription>账户身份、Token 与代理信息</DialogDescription>
          </DialogHeader>
          {detailAccount ? (
            <>
              <dl className="grid grid-cols-2 gap-x-5 gap-y-5 text-sm">
                <div className="col-span-2 space-y-1.5">
                  <dt className="text-xs text-stone-500">账号邮箱</dt>
                  <dd className="break-all font-medium text-stone-900">{detailAccount.email || "—"}</dd>
                </div>
                <div className="space-y-1.5">
                  <dt className="text-xs text-stone-500">类型 / 来源</dt>
                  <dd>{displayAccountType(detailAccount)} · {displayAccountSource(detailAccount)}</dd>
                </div>
                <div className="space-y-1.5">
                  <dt className="text-xs text-stone-500">状态</dt>
                  <dd>{detailAccount.status}</dd>
                </div>
                <div className="space-y-1.5">
                  <dt className="text-xs text-stone-500">创建时间</dt>
                  <dd>{formatBrowserDateTime(detailAccount.created_at)}</dd>
                </div>
                <div className="space-y-1.5">
                  <dt className="text-xs text-stone-500">最近使用</dt>
                  <dd>{formatBrowserDateTime(detailAccount.last_used_at)}</dd>
                </div>
                <div className="col-span-2 space-y-1.5">
                  <dt className="text-xs text-stone-500">账号代理</dt>
                  <dd className="space-y-1">
                    <div>{detailAccount.proxy_assignment?.name || (detailAccount.proxy ? "专属代理" : "统一代理")}</div>
                    {detailAccount.proxy_assignment?.exit_ip ? <div className="font-mono text-xs text-stone-500">{detailAccount.proxy_assignment.exit_ip}</div> : null}
                    {detailAccount.proxy_assignment?.assigned_name && !detailAccount.proxy_assignment.pool_enabled ? (
                      <div className="text-xs text-stone-500">已选 {detailAccount.proxy_assignment.assigned_name} · 池未开启</div>
                    ) : null}
                  </dd>
                </div>
                <div className="col-span-2 space-y-1.5 border-t border-stone-100 pt-4">
                  <dt className="text-xs text-stone-500">Token</dt>
                  <dd className="flex items-center justify-between gap-3">
                    <span className="font-mono text-xs">{maskToken(detailAccount.access_token)}</span>
                    <Button variant="outline" size="sm" className="rounded-lg border-stone-200"
                      onClick={() => { void navigator.clipboard.writeText(detailAccount.access_token); toast.success("Token 已复制"); }}>
                      <Copy className="size-3.5" />复制完整 Token
                    </Button>
                  </dd>
                </div>
              </dl>
              <DialogFooter className="border-t border-stone-100 pt-4">
                <Button variant="outline" className="rounded-xl" onClick={() => setDetailToken(null)}>关闭</Button>
                <Button className="rounded-xl" disabled={isUpdating} onClick={() => { setDetailToken(null); openEditDialog(detailAccount); }}>
                  <Pencil className="size-4" />编辑账户
                </Button>
              </DialogFooter>
            </>
          ) : null}
        </DialogContent>
      </Dialog>

      <section aria-label="账户概览" className="grid gap-3 md:grid-cols-2 xl:grid-cols-4">
        <Card className="pool-metric rounded-2xl md:col-span-2">
          <CardContent className="p-5">
            <div className="mb-4 flex items-center justify-between text-xs text-stone-500">
              <span>账户总数</span><UserRound className="size-4" />
            </div>
            <div className="flex flex-wrap items-end justify-between gap-4">
              <div className="flex items-baseline gap-2">
                <span className="text-3xl font-semibold tracking-tight text-stone-900 tabular-nums">{overview.total}</span>
                <span className="text-xs text-stone-400">个账户</span>
              </div>
              <div className="flex flex-wrap gap-x-4 gap-y-2">
                {accountMetrics.map((item) => (
                  <div key={item.key} className="space-y-1">
                    <div className="flex items-center gap-1.5 text-[11px] text-stone-500">
                      <span className={cn("size-1.5 rounded-full bg-current", item.color)} />{item.label}
                    </div>
                    <div className="text-sm font-semibold text-stone-700 tabular-nums">{overview[item.key]}</div>
                  </div>
                ))}
              </div>
            </div>
          </CardContent>
        </Card>
        <Card className="pool-metric rounded-2xl">
          <CardContent className="p-5">
            <div className="mb-4 flex items-center justify-between text-xs text-stone-500">
              <span>图片可用次数</span><ImageIcon className="size-4" />
            </div>
            <div className="flex items-baseline gap-2">
              <span className="text-3xl font-semibold tracking-tight text-stone-900 tabular-nums">{overview.quota}</span>
              <span className="text-xs text-stone-400">次</span>
            </div>
            <p className="mt-2 text-[11px] text-stone-500">正常账户的图片余量</p>
          </CardContent>
        </Card>
        <Card className="pool-metric rounded-2xl">
          <CardContent className="p-5">
            <div className="mb-4 flex items-center justify-between text-xs text-stone-500">
              <span>对话额度已知</span><MessageSquare className="size-4" />
            </div>
            <div className="flex items-baseline gap-2">
              <span className="text-3xl font-semibold tracking-tight text-stone-900 tabular-nums">{conversationReportedCount}</span>
              <span className="text-xs text-stone-400">/ {accounts.length} 个账户</span>
            </div>
            <p className="mt-2 text-[11px] text-stone-500">各项对话次数见账户列表</p>
          </CardContent>
        </Card>
      </section>

      <details className="pool-surface pool-models group overflow-hidden rounded-xl">
        <summary className="flex cursor-pointer list-none items-center justify-between gap-3 px-4 py-3">
          <span className="flex items-center gap-2 text-xs font-medium text-stone-600">
            <img src="/openai.svg" alt="" aria-hidden="true" className="pool-model-logo size-3.5" />
            系统可用模型
            <span className="rounded-md bg-stone-100 px-1.5 py-0.5 text-[10px] tabular-nums">{isLoadingModels ? "…" : availableModels.length}</span>
          </span>
          <ChevronDown className="size-3.5 text-stone-400 transition-transform group-open:rotate-180" />
        </summary>
        <div className="flex flex-wrap gap-2 border-t border-stone-100 p-4">
          {availableModels.length > 0 ? availableModels.map((model) => (
            <button key={model.id} type="button"
              className="pool-model inline-flex cursor-pointer items-center rounded-lg border px-2.5 py-1.5 font-mono text-xs font-medium text-stone-700 transition-colors"
              onClick={() => { void navigator.clipboard.writeText(model.id); toast.success("模型名已复制"); }}
              title={"点击复制 " + model.id}>
              {model.id}
            </button>
          )) : (
            <span className="text-xs text-stone-400">{isLoadingModels ? "正在加载模型列表..." : "当前暂无可用模型"}</span>
          )}
        </div>
      </details>

      <section className="pool-list-section">
        <div className="pool-list-toolbar flex flex-col gap-3 p-4 lg:flex-row lg:items-center lg:justify-between">
          <div className="flex items-center gap-3">
            <h2 className="text-sm font-semibold tracking-tight text-stone-900">账户列表</h2>
            <Badge variant="secondary" className="rounded-md bg-stone-100 px-1.5 py-0.5 text-[10px] text-stone-500 tabular-nums">
              {filteredAccounts.length}
            </Badge>
          </div>

          <div className="grid grid-cols-2 gap-2 lg:flex lg:items-center">
            <div className="relative col-span-2 min-w-0 lg:w-[260px]">
              <Search className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-stone-400" />
              <Input
                value={query}
                onChange={(event) => {
                  setQuery(event.target.value);
                  setPage(1);
                }}
                placeholder="搜索账号邮箱…"
                aria-label="搜索账号邮箱"
                className="pool-action h-9 rounded-lg pl-10 text-xs"
              />
            </div>
            <Select
              value={typeFilter}
              onValueChange={(value) => {
                setTypeFilter(value);
                setPage(1);
              }}
            >
              <SelectTrigger aria-label="筛选账户类型" className="pool-action h-9 w-full rounded-lg text-xs lg:w-[128px]">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {accountTypeOptions.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Select
              value={statusFilter}
              onValueChange={(value) => {
                setStatusFilter(value as AccountStatus | "all");
                setPage(1);
              }}
            >
              <SelectTrigger aria-label="筛选账户状态" className="pool-action h-9 w-full rounded-lg text-xs lg:w-[128px]">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {accountStatusOptions.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        </div>

        {isLoading && accounts.length === 0 ? (
          <Card className="rounded-2xl border-white/80 bg-white/90 shadow-sm">
            <CardContent className="flex flex-col items-center justify-center gap-3 px-6 py-14 text-center">
              <div className="rounded-xl bg-stone-100 p-3 text-stone-500">
                <LoaderCircle className="size-5 animate-spin" />
              </div>
              <div className="space-y-1">
                <p className="text-sm font-medium text-stone-700">正在加载账户</p>
                <p className="text-sm text-stone-500">从后端同步账号列表和状态。</p>
              </div>
            </CardContent>
          </Card>
        ) : null}

        <Card
          className={cn(
            "pool-surface pool-table overflow-hidden rounded-none border-0 shadow-none",
            isLoading && accounts.length === 0 ? "hidden" : "",
          )}
        >
          <CardContent className="space-y-0 p-0">
            {selectedTokens.length > 0 ? (
            <div className="pool-bulk-bar flex items-center justify-between gap-3 border-b border-stone-100 px-4 py-2">
              <div className="flex flex-wrap items-center gap-2 text-sm text-stone-500">
                <span className="mr-2 text-xs font-medium text-stone-700">已选择 {selectedTokens.length} 项</span>
                <Button
                  variant="ghost"
                  className="h-8 rounded-lg px-3 text-stone-500 hover:bg-stone-100"
                  onClick={() => void handleRefreshAccounts(selectedTokens)}
                  disabled={selectedTokens.length === 0 || isRefreshing}
                >
                  {isRefreshing ? <LoaderCircle className="size-4 animate-spin" /> : <RefreshCw className="size-4" />}
                  刷新所选额度
                </Button>
                <Button
                  variant="ghost"
                  className="h-8 rounded-lg px-3 text-amber-600 hover:bg-amber-50 hover:text-amber-700"
                  onClick={() => void handleReLogin(selectedTokens)}
                  disabled={selectedTokens.length === 0 || isRelogining}
                  title="尝试密码登录恢复账号"
                >
                  {isRelogining ? <LoaderCircle className="size-4 animate-spin" /> : <LogIn className="size-4" />}
                  尝试恢复异常账号
                </Button>
                <Button
                  variant="ghost"
                  className="h-8 rounded-lg px-3 text-rose-500 hover:bg-rose-50 hover:text-rose-600"
                  onClick={() => void handleDeleteTokens(selectedTokens)}
                  disabled={selectedTokens.length === 0 || isDeleting}
                >
                  {isDeleting ? <LoaderCircle className="size-4 animate-spin" /> : <Trash2 className="size-4" />}
                  删除所选
                </Button>
              </div>
              <Button variant="ghost" size="icon" className="size-8 shrink-0 rounded-lg text-stone-500"
                aria-label="取消选择" onClick={() => setSelectedIds([])}><X className="size-3.5" /></Button>
            </div>
            ) : null}

            <div className="overflow-x-auto">
              <table className="w-full min-w-[1040px] whitespace-nowrap text-left">
                <thead className="border-b border-stone-100 text-[11px] font-medium text-stone-500">
                  <tr>
                    <th className="w-12 px-4 py-3">
                      <Checkbox
                        checked={allCurrentSelected}
                        onCheckedChange={(checked) => toggleSelectAll(Boolean(checked))}
                        aria-label="选择当前页全部账户"
                      />
                    </th>
                    <th className="w-64 px-4 py-3">账户</th>
                    <th className="w-24 px-4 py-3">状态</th>
                    <th className="w-44 px-4 py-3">
                      <span className="inline-flex items-center gap-1.5">对话额度
                        <Info className="size-3" aria-label="未识别到次数时显示未知，各项对话额度独立展示" role="img">
                          <title>未识别到次数时显示未知，各项对话额度独立展示</title>
                        </Info>
                      </span>
                    </th>
                    <th className="w-32 px-4 py-3">图片额度</th>
                    <th className="w-32 px-4 py-3">上传额度</th>
                    <th className="w-36 px-4 py-3">任务统计</th>
                    <th className="w-28 px-4 py-3 text-right">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {currentRows.map((account) => {
                    const status = statusMeta[account.status];
                    const StatusIcon = status.icon;

                    return (
                      <tr
                        key={account.access_token}
                        data-selected={selectedIds.includes(account.access_token)}
                        className="border-b border-stone-100/80 text-sm text-stone-600 transition-colors"
                      >
                        <td className="px-4 py-3">
                          <Checkbox
                            checked={selectedIds.includes(account.access_token)}
                            aria-label={"选择账户 " + (account.email || maskToken(account.access_token))}
                            onCheckedChange={(checked) => {
                              setSelectedIds((prev) =>
                                checked
                                  ? Array.from(new Set([...prev, account.access_token]))
                                  : prev.filter((item) => item !== account.access_token),
                              );
                            }}
                          />
                        </td>
                        <td className="px-4 py-3">
                          <div className="space-y-1.5">
                            <button type="button" className="pool-account-name flex max-w-64 items-center gap-2 text-left text-xs font-semibold text-stone-900"
                              onClick={() => setDetailToken(account.access_token)} title="查看账户详情">
                              <span className="truncate">{account.email || maskToken(account.access_token)}</span>
                              <ChevronRight className="size-3 shrink-0 text-stone-400" />
                            </button>
                            <div className="text-[11px] text-stone-500">{displayAccountType(account)} · {displayAccountSource(account)}</div>
                          </div>
                        </td>
                        <td className="px-4 py-3">
                          <Badge
                            variant={status.badge}
                            className="inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px]"
                            title={account.status === "限流" ? "图片额度限流，对话次数独立展示" : account.status}
                          >
                            <StatusIcon className="size-3.5" />
                            {account.status}
                          </Badge>
                        </td>
                        <td className="px-4 py-3">
                          <ConversationQuota account={account} />
                        </td>
                        <td className="px-4 py-3">
                          <div className="space-y-0.5 text-xs leading-5 text-stone-500" title={formatRestoreAt(account.restore_at).absolute}>
                            <div className={cn("font-semibold", account.quota === 0 ? "text-amber-600" : "text-stone-700")}>{formatQuota(account)} 次</div>
                            {account.restore_at ? <div className="text-[11px] text-stone-400">{formatRestoreAt(account.restore_at).relative}</div> : null}
                          </div>
                        </td>
                        <td className="px-4 py-3 text-xs leading-5 text-stone-500">
                          {(() => {
                            if (account.source_type === "codex") return "不适用";
                            const blockedUntil = parseServerDate(account.upload_blocked_until)?.getTime() ?? 0;
                            const resetAt = parseServerDate(account.upload_reset_at)?.getTime() ?? 0;
                            const blocked = blockedUntil > Date.now();
                            const expired = resetAt > 0 && resetAt <= Date.now();
                            const remaining = expired ? null : account.upload_remaining;
                            const restoreAt = blocked ? account.upload_blocked_until : account.upload_reset_at;
                            return (
                              <div className="space-y-0.5" title={[account.upload_last_error || "优先使用上传余量至少20次的账号；没有可用优先账号时尝试低额度备用；缓存参考图可复用；未知额度允许尝试", restoreAt ? formatRestoreAt(restoreAt).absolute : ""].filter(Boolean).join("\n")}>
                                <div className={blocked || (remaining != null && remaining < 20) ? "font-medium text-amber-600" : "font-medium text-stone-700"}>
                                  {blocked ? "受限" : remaining == null ? "未知" : `${remaining} 次${remaining < 20 ? " · 低" : ""}`}
                                </div>
                                {restoreAt && (parseServerDate(restoreAt)?.getTime() ?? 0) > Date.now() ? (
                                  <div>{formatRestoreAt(restoreAt).relative}</div>
                                ) : expired ? <div>待刷新</div> : null}
                              </div>
                            );
                          })()}
                        </td>
                        <td className="px-4 py-3 text-xs">
                          <div className="space-y-1.5">
                            <div className={cn("font-medium", (account.image_inflight ?? 0) > 0 ? "text-amber-600" : "text-stone-600")}
                              title={(account.image_inflight ?? 0) > 0 ? "当前正在生成的图片数。号池空闲时持续大于 0，可能有并发槽位未释放" : "当前无在途生图任务"}>
                              {account.image_inflight ?? 0} <span className="font-normal text-stone-500">在途</span>
                            </div>
                            <div className="text-[11px] text-stone-400">成功 {account.success} · <span className={account.fail > 0 ? "text-rose-500" : ""}>失败 {account.fail}</span></div>
                          </div>
                        </td>
                        <td className="px-4 py-3">
                          <div className="flex items-center justify-end gap-0.5 text-stone-400">
                            <button
                              type="button"
                              className="rounded-lg p-2 transition hover:bg-stone-100 hover:text-stone-700"
                              onClick={() => openEditDialog(account)}
                              disabled={isUpdating}
                              aria-label="编辑账户"
                              title="编辑账户与代理"
                            >
                              <Pencil className="size-4" />
                            </button>
                            <button
                              type="button"
                              className="rounded-lg p-2 transition hover:bg-stone-100 hover:text-stone-700"
                              onClick={() => void handleRefreshAccounts([account.access_token])}
                              disabled={isRefreshing || refreshingTokens.has(account.access_token)}
                              aria-label="刷新账户额度"
                              title="刷新账户额度"
                            >
                              <RefreshCw className={cn("size-4", (isRefreshing || refreshingTokens.has(account.access_token)) ? "animate-spin" : "")} />
                            </button>
                            <button
                              type="button"
                              className="rounded-lg p-2 transition hover:bg-rose-50 hover:text-rose-500"
                              onClick={() => void handleDeleteTokens([account.access_token])}
                              disabled={isDeleting}
                              aria-label="删除账户"
                              title="删除账户"
                            >
                              <Trash2 className="size-4" />
                            </button>
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>

              {!isLoading && currentRows.length === 0 ? (
                <div className="flex flex-col items-center justify-center gap-3 px-6 py-14 text-center">
                  <div className="rounded-xl bg-stone-100 p-3 text-stone-500">
                    <Search className="size-5" />
                  </div>
                  <div className="space-y-1">
                    <p className="text-sm font-medium text-stone-700">没有匹配的账户</p>
                    <p className="text-sm text-stone-500">调整筛选条件或搜索关键字后重试。</p>
                  </div>
                </div>
              ) : null}
            </div>

            <div className="border-t border-stone-100 px-4 py-3">
              <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                <div className="shrink-0 text-[11px] text-stone-500">
                显示第 {filteredAccounts.length === 0 ? 0 : startIndex + 1} -{" "}
                {Math.min(startIndex + Number(pageSize), filteredAccounts.length)} 条，共{" "}
                {filteredAccounts.length} 条
                </div>

                <div className="flex items-center gap-1.5 overflow-x-auto whitespace-nowrap">
                <span className="mr-2 shrink-0 text-[11px] leading-none text-stone-500">
                  {safePage} / {pageCount} 页
                </span>
                <Select
                  value={pageSize}
                  onValueChange={(value) => {
                    setPageSize(value);
                    setPage(1);
                  }}
                >
                  <SelectTrigger aria-label="每页账户数量" className="pool-action mr-1 h-8 w-[100px] shrink-0 rounded-lg text-xs leading-none">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="10">10 / 页</SelectItem>
                    <SelectItem value="20">20 / 页</SelectItem>
                    <SelectItem value="50">50 / 页</SelectItem>
                    <SelectItem value="100">100 / 页</SelectItem>
                  </SelectContent>
                </Select>
                <Button
                  variant="outline"
                  size="icon"
                  className="pool-action size-8 shrink-0 rounded-lg"
                  disabled={safePage <= 1}
                  onClick={() => setPage((prev) => Math.max(1, prev - 1))}
                  aria-label="上一页"
                >
                  <ChevronLeft className="size-4" />
                </Button>
                {paginationItems.map((item, index) =>
                  item === "..." ? (
                    <span key={`ellipsis-${index}`} className="px-1 text-sm text-stone-400">
                      ...
                    </span>
                  ) : (
                    <Button
                      key={item}
                      variant={item === safePage ? "default" : "outline"}
                      className={cn(
                        "h-8 min-w-8 shrink-0 rounded-lg px-2.5 text-xs",
                        item === safePage
                          ? "bg-stone-950 text-white hover:bg-stone-800"
                          : "pool-action",
                      )}
                      onClick={() => setPage(item)}
                      aria-label={"第 " + item + " 页"}
                      aria-current={item === safePage ? "page" : undefined}
                    >
                      {item}
                    </Button>
                  ),
                )}
                <Button
                  variant="outline"
                  size="icon"
                  className="pool-action size-8 shrink-0 rounded-lg"
                  disabled={safePage >= pageCount}
                  onClick={() => setPage((prev) => Math.min(pageCount, prev + 1))}
                  aria-label="下一页"
                >
                  <ChevronRight className="size-4" />
                </Button>
                </div>
              </div>
            </div>
          </CardContent>
        </Card>
      </section>
    </div>
  );
}

export default function AccountsPage() {
  const { isCheckingAuth, session } = useAuthGuard(["admin"]);

  if (isCheckingAuth || !session || session.role !== "admin") {
    return (
      <div className="flex min-h-[40vh] items-center justify-center">
        <LoaderCircle className="size-5 animate-spin text-stone-400" />
      </div>
    );
  }

  return <AccountsPageContent />;
}

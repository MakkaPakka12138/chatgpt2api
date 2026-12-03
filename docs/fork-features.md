# Fork 功能说明（Go 版）

本 fork 基于上游 Go 重构版（v2.1.0），移植了原 Python fork 的号池调度、参考图上传额度、异常账号隔离、代理池、上游网络重试与诊断等功能。本文按功能说明行为、配置与管理接口；所有管理接口都要求管理员密钥。

## 账号调度模式

设置 → 账号维护 → 账号调度模式，配置项 `account.scheduling_mode`（`round_robin` 默认 / `sequential`），保存后立即应用于后续文本和生图请求。旧配置缺失时按轮询处理。

- 轮询：按最久未使用分散请求；带参考图时优先选择已缓存全部参考图的账号。
- 顺序使用：按账号存储顺序优先选择第一个满足条件的账号。前面的账号额度耗尽、异常、套餐不匹配、并发占满或本次已排除时才使用后面的账号；恢复后重新获得优先级。每个上传额度层内保持存储顺序。

单账号并发限制、生图失败重试规则保持不变。文本对话没有剩余额度判定，顺序模式持续使用前面的可用账号。

## 参考图上传与额度

网页端生图的文件上传额度与生图额度分开处理；Codex 线路直接提交图片内容，不占用上传额度，号池显示“不适用”。

**一次上传、多次复用**：同一账号、相同图片内容复用已确认的文件 ID（按 SHA-256 判断，与文件名无关）。并发提交相同参考图只上传一次；失败的上传不缓存。缓存在当前进程内，最多 512 条，有效期 1 小时；文件 ID 不跨账号共享。

**上传额度**：账号刷新时，若 `conversation/init` 的 `limits_progress` 返回可识别的上传项目（`file_upload` 等），保存剩余次数和恢复时间；未返回时显示“未知”，不推算。实际创建文件才扣减，缓存命中不扣减；正在创建的文件预占额度，避免并发任务同时用掉最后一次。恢复时间到达后旧余量失效，变为未知。

**选号分层**：带新参考图的请求按未缓存图片数筛选账号：

1. 优先账号：余量未知或不少于 20，且足够上传本次全部未缓存图片；
2. 备用账号：余量低于 20 但足够上传本次图片；
3. 最后兜底：没有任何账号能覆盖本次上传时，才使用剩余不少于 3 次的账号，并把参考图按“已缓存 + 剩余上传次数”从第 1 张开始裁剪（例如剩 3 次、4 张新图时只发送前 3 张），调用日志记录 `image_reference_truncated`；能保留的少于 3 张时不裁剪（`image_reference_truncation_skipped`）。兜底选择写入账号日志“低上传额度账号最后兜底”。

已缓存全部参考图的账号不消耗新上传额度，照常参加优先调度；纯文生图不受上传额度影响。

**上传冷却**：文件接口返回上传上限或 HTTP 429 时，账号进入独立的上传冷却：优先取 `Retry-After`，其次取错误文本中的分钟数，都没有时按 1 小时。只设置上传冷却，不禁用账号、不清空生图额度。

**重试**：

- 上传上限：排除该账号，最多换号重试一次；仍失败或没有其他满足条件的账号时返回 429 `file_upload_limit`。
- 命中缓存的参考图在 `/backend-api/f/conversation` 返回空 500：清除本次文件缓存，原账号仍符合条件时优先复用，重新上传后最多重试一次（`reference_upload_cache_retry`）。
- 上游明确报告文件失效（`file_not_found` / `invalid_file_id` / `file_expired`）：清除该账号缓存，最多换号重试一次。

**延迟删除会话**：开启“任务结束后移除对话”（`remove_conversation_after_result`）时，图片会话生成成功后删除。使用参考图的会话延迟到相关文件已不在缓存、也没有生成请求持有后才删除，避免删除后复用旧文件 ID 得到空 500。待删任务保存在数据库表 `reference_cleanup_jobs`，每 5 秒检查，网络失败最多尝试 3 次，重启后重新开始。

## 异常账号隔离

管理员导航“异常账号”（`/accounts/abnormal`）。开启“自动移除异常账号”（`auto_remove_invalid_accounts`）时，登录失效的账号不再直接删除，而是移出调度池并保留全部资料（含刷新 token），随数据库备份。未开启时，标为“异常”的号池账号同样出现在此页面。

隔离账号不参与轮询、额度筛选和批量刷新，重启后仍保留。页面支持搜索、分页、验证恢复和确认删除：

- 验证恢复使用现有 token 刷新与远端验证；验证期间保持异常，通过才回到号池，失败继续保留在列表。
- 删除只作用于仍处于隔离或异常状态的记录，已恢复的账号不会被过期页面误删。
- 重新导入同一邮箱的账号会放回号池。

接口：

- `GET /api/accounts/abnormal`：列表，不返回刷新 token、身份 token 和密码。
- `POST /api/accounts/abnormal/recover`：`{"tokens": [...]}`（1–20 个），返回 `restored`、`errors` 和最新列表；已有验证进行中时返回 409。
- `DELETE /api/accounts/abnormal`：`{"tokens": [...]}`。

生图前账号验证失败（网络、403 等）会保留诊断：没有找到账号时若有验证错误，返回 502 `account_validation_failed`（而不是额度不足），管理员日志的 `account_selection` 记录每个账号的错误类别和已去除凭据的错误文本。

## 号池状态缓存接口

`GET /api/pool/status`，每 5 分钟从本地账号状态生成快照，查询只读缓存、不访问上游，不返回 token、密码、邮箱或代理凭据。

| 字段 | 内容 |
| --- | --- |
| `status` | 至少一个正常账号有生图额度时为 `ok`，否则 `degraded` |
| `version`、`scheduling_mode` | 版本与调度模式 |
| `accounts.total` / `in_pool` / `quarantined` | 全部保留账号、调度池内、隔离数 |
| `accounts.normal` / `limited` / `abnormal` / `disabled` | 调度池内各状态数量 |
| `accounts.by_type` / `by_source` | 套餐、来源（web / codex）分布 |
| `images.remaining_total` / `eligible_accounts` / `inflight` | 正常账号剩余生图额度、可用账号数、在途数 |
| `images.success_total` / `fail_total` / `next_reset_at` | 累计成功失败、最早恢复时间 |
| `uploads.known_remaining_total` / `available_known_remaining` | 已知上传余量合计、符合新上传条件账号的余量 |
| `uploads.unknown_accounts` / `low_accounts` / `blocked_accounts` | 未知、低于 20、冷却中（可能重叠） |
| `uploads.eligible_accounts` / `not_applicable_accounts` / `switch_threshold` | 新上传优先账号数、Codex 数、门槛 20 |
| `cache.updated_at` / `age_seconds` / `stale` | 快照时间、距今秒数；超过 10 分钟未更新为 `stale` |

Python 版的 `accounts.cumulative_total` 在 Go 版没有对应计数，已去掉。

## 可选代理池

设置 → 代理池，默认关闭；关闭时保持原有“账号专属代理 > 统一代理”的优先级。开启后，没有专属代理的账号自动分配检测通过的池内代理，绑定按邮箱持久保存在数据库（`proxy_pool_bindings`），token 刷新和重启后不变；开关与检测间隔写入 `config.yaml` 的 `proxy_pool`。

- 每个检测周期（默认 300 秒）查询出口 IP，并访问 ChatGPT CSRF 接口；IP 查询失败不判定故障，403/429 标记目标受阻，上游 5xx 不判定代理故障。
- 实际请求出现网络层错误会安排提前检测；连续 3 次确认异常后进入冷却，整组账号迁移到同一健康节点（同一出口 IP 的其他入口一起迁移），没有备用时回退统一代理。冷却 300 秒后连续 2 次通过才恢复，原账号不自动搬回。
- 每个节点设置生图并发上限，同一出口 IP 的节点共享其中最小的上限。
- 账号编辑可选：自动分配、统一代理、池内指定节点、手填专属代理。已有手填专属代理的账号不会被自动覆盖。
- 号池账号详情显示当前代理名称与出口 IP；节点列表不返回代理用户名密码，编辑时地址留空保留原值。

接口：`GET /api/proxy-pool`；`POST /api/proxy-pool/settings`（`enabled`、`check_interval_seconds`）；`POST /api/proxy-pool/nodes`、`PUT|DELETE /api/proxy-pool/nodes/{id}`（`name`、`url`、`enabled`、`max_concurrency`）；`POST /api/proxy-pool/nodes/{id}/check`；`POST /api/accounts/update` 新增 `proxy_pool_choice`（`auto` / `global` / `legacy` / 节点 ID）。

## 上游网络重试与备用代理

设置 → 网络代理 → 网络重试与备用代理，`config.yaml`：

```yaml
upstream_resilience:
  enabled: true
  retry_attempts: 2          # 0–5
  retry_base_delay_secs: 1   # 0.5–10
  retry_max_delay_secs: 8    # 1–60，且不小于基础等待
  backup_proxy_url: http://172.17.0.1:4583
  failover_cooldown_secs: 60 # 10–600
```

- 生图前账号验证遇到网络层失败（DNS、拒绝连接、代理/TLS 握手、连接重置）时，对同一账号按 `基础 × 2ⁿ` 退避重试；HTTP 401/403/429/5xx、登录失效、额度不足不在重试范围。
- 统一代理（全局代理或单代理出站）出现网络层失败后，冷却期内的新请求改走备用代理，期满回到主代理；备用代理也失败时立即回到主代理。账号专属代理和代理池节点不参与切换。
- `GET /api/proxy/runtime` 的 `status.failover` 返回是否在备用代理、剩余冷却、切换次数和最近错误（已去除凭据）。

上游自带的幂等请求重试（首页、对话凭证、prepare、会话读取，15 秒预算）保持不变。

## 普通对话连接重试与诊断

Chat Completions、Responses 和 Messages 在建立连接阶段失败（DNS、拒绝连接、代理握手、TLS 握手）、尚未输出文字且上游未接受对话时，等待 1 秒以原账号新建连接重试一次。`/backend-api/f/conversation` 返回成功即视为上游已接受，此后即使流中断也不重新提交；读取超时、连接重置和 HTTP 错误不重放。登录失效时沿用原有的刷新凭证或换号逻辑。

每条调用日志带 `request_id`，管理员日志详情新增“连接与重试”：每次尝试的账号、代理来源与无凭据地址、失败阶段、每个 HTTP 步骤的目标（不含 query）、状态码或错误类别、耗时、首次文字等待和重试动作。容器日志输出同一 `request_id` 的 `text_upstream_attempt` 事件。不记录请求头、Cookie、代理密码、完整 token 或请求/响应正文；每次尝试最多 16 个步骤。

## 浏览器时区

前端时间按浏览器时区显示。服务端新写入的调用日志、事件、图片和账号时间统一为带 `Z` 的 UTC ISO 时间；历史记录没有时区时按 UTC 解析。

日志和图库的日期筛选在浏览器换算为 UTC 边界：开始日当地零点 `start_at`，结束日次日当地零点 `end_before`（排他），支持 23/25 小时的夏令时日期；`GET /api/logs`、`GET /api/images` 和 `POST /api/images/delete` 都接受这两个参数，旧的 `start_date` / `end_date` 继续兼容。

## 用量统计

Go 版使用 `tiktoken-go/tokenizer`，计数表已编译进二进制，运行时不下载，原 Python 版的离线计数文件打包不再需要。

## 飞书告警与邮箱额度

设置 → 告警通知单独保存，立即生效：

- 飞书机器人地址、签名密钥、邮箱额度接口只回显“已设置”，留空保持原值，可单独清除；环境变量 `FEISHU_WEBHOOK_URL`、`FEISHU_SECRET` 优先。
- 每分钟检查一次：号池连续 `account_empty_minutes`（默认 10）分钟没有正常账号时发红色告警卡片，恢复后发绿色恢复卡片；邮箱剩余额度低于 `mail_quota_percent`（默认 10%）时同样告警与恢复。只在状态翻转时发送。
- 邮箱额度接口返回 `{"code": 0, "data": {"quota_left", "quota_total", "quota_used"}}`，不走代理、不跟随跳转，结果缓存 30 秒；连接失败的提示不包含地址。号池页显示剩余、已用和比例。
- 接口：`GET /api/mail-quota?refresh=1`、`GET /api/alerts`、`POST /api/alerts/settings`、`POST /api/alerts/test`（仅管理员）。

## 日志筛选

`GET /api/logs` 支持 `status`、`keyword`（简述、详情全文或日志 ID）、`model`、`key_name`、`account`，文本按包含匹配、忽略大小写。列表去掉进度事件和连接记录、截断长文本（请求内容 240 字），`GET /api/logs/:id` 返回完整记录，前端打开详情时按需加载。

## 生图模型别名

`image_model_aliases` 中的模型名与 `image_model_name` 走同一条生图链路，`/v1/models` 把它们标为图片模型。默认沿用原 Python 版白名单：gpt-image-2、gpt-image-2.5-sunburst、gpt-image-2.5-flare、gpt-image-2.6-sunburst、gpt-image-2.6-flare。

## 从原 Python 版迁移

`chatgpt2api migrate-legacy -config <原 config.json> -data <原 data 目录>` 生成当前目录的 `config.yaml` 并把账号写入数据库，输出迁移与跳过的项目；加 `-dry-run` 只检查。详见 [fork-deployment-192.168.3.3.md](fork-deployment-192.168.3.3.md)。

## 对话补号与图片总额度储备

设置 → 账号储备新增“对话补号”开关（默认关闭）及四个参数，沿用原 Python 版的配置名：

- `text_enabled`、`min_text_accounts`（默认 5）、`min_text_quota`（默认 100）、`text_account_capacity`（默认 50）：对话额度取账号额度项里的对话类额度（`reason`、chat/text/gpt 等），减去刷新后本地已完成的对话次数。需要的新账号数取“缺几个可用对话账号”和“缺多少总额度 ÷ 新账号预计额度”的较大值；额度未知的账号先等刷新确认，不触发注册。
- `min_image_quota`（默认 30）：按需或巡查补号开启时，号池剩余生图总额度保持在该值以上。
- 对话补号产生的注册单只要求新账号有对话额度即可入池；图片缺口产生的仍要求生图额度。
- 对话选号优先有额度的账号，其次额度未知的账号；上游返回 429 时暂停该账号的对话调度（`Retry-After` 或“任务等待资源上限”），未输出内容时换号重试。开启对话补号且没有可用账号时，请求会唤醒补号并等待，最长为“任务等待资源上限”。

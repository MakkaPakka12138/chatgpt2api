# OpenAI Control / chatgpt2api / 注册服务联动（Go 版）

A = OpenAI Control，B = 本服务 chatgpt2api，C = 注册服务（gpt-auto-register）。

## 配置顺序

1. C 启动环境设置 `REGISTRATION_SERVICE_KEY`（独立的随机密钥），`REGISTRATION_MAX_CONCURRENCY` 默认 3。C 使用已有邮箱配置；在 C「代理池 → 注册代理 API」保存代理源或设置 `PROXY_SOURCE_URL`。
2. B 后台「设置 → 账号储备」填写 C 的服务根地址（例如 `http://host:8765`）和相同密钥，保存后点“检查已保存的连接”。设置最低可用账号数、最大注册并发，再按需打开**按需补号**和**巡查补号**，两者互不影响。
3. A 保留 `LOCAL_API_IMAGE_BASE_URL=http://B:13000/v1` 和 B 的访问密钥，`LOCAL_API_IMAGE_ASYNC_TASKS_ENABLED=true`。
4. 部署顺序 C、B、A。B 只运行一个进程（调度状态在进程内）。

两个补号开关默认关闭，升级不会因此产生注册任务。

## 异步图片任务接口（B）

与原 Python 版接口保持一致，任意有效密钥可用，任务按密钥隔离：

- `POST /api/image-tasks/generations`：JSON，`client_task_id`（必填，≤200）、`prompt`、`model`、`size`、`quality`、`n`（1–4）、`business_task_id`、`demand_key`、`remaining_images`（0–10000）。
- `POST /api/image-tasks/edits`：multipart（`image` / `image[]` / `mask` 文件或图片地址）或 JSON 图片引用，字段同上。
- `GET /api/image-tasks?ids=a,b`：返回 `items` 和 `missing_ids`；不带 ids 返回该密钥的全部任务。
- `POST /api/image-tasks/{id}/cancel`：排队任务立即取消；已开始的上游生成先跑完，防止 A 切换渠道造成重复生成。跑完后已出的图仍按 `success` 返回（额度已经消耗），一张没出才进入错误终态。
- `POST /api/image-tasks/{id}/resume-poll`：`extra_timeout_secs`（5–120），对生图超时但已有会话号的任务继续等待结果。

同一 `client_task_id` 重复提交返回原任务；输入不同（`remaining_images` 除外）返回 400。状态沿用 `queued/running/success/error`，`phase` 为 `queued_generation`、`waiting_account`、`generating`、`cancelling`、`success`、`error`。成功结果 `data` 为 `[{url, revised_prompt}]`，附带 `usage`。`n > 1` 时部分张数失败也返回 `success`：`data` 只含已出的图，`partial: true`，`error` 写明请求与生成张数及失败原因；调用方按 `data` 实际张数计数。

调用方传入的模型名（如 `gpt-image-2`）不是本服务配置的生图模型名时，统一按配置的生图模型生成，任务记录仍显示原模型名。

调度：排队任务按提交顺序，在“图片任务并发”内、账号剩余额度和并发槽位足够时开始生成。额度不够时进入 `waiting_account` 并唤醒补号；未启用自动补号且没有任何可用额度时直接返回 `capacity_unavailable`；等待超过“任务等待资源上限”也返回 `capacity_unavailable`。生成中遇到额度不足且开启了自动补号时，任务回到队列等待新账号。

恢复：任务记录保存在数据库表 `image_api_tasks`，输入保存在 `data/image_task_inputs/`。重启后未开始的排队任务继续；已开始但进程中断的标记 `execution_interrupted`，不会盲目重复消耗额度。已结束任务超过图片保留天数后清理。

## 补号计算

补号目标取以下两项中已开启的较大值，再扣除注册中的数量：

```text
巡查：max(最低可用账号数 - 满足储备额度的账号数,
         ceil((最低账号数 × 每号储备额度 - 现有可用额度) / 新号预计额度))
按需：ceil((待生成图片数 - 现有可用额度) / 新号预计额度)
```

待生成图片数 = 未完成任务的张数 + 每组（`demand_key`）最近一次提交预告的后续张数（`remaining_images - n`，5 分钟内有效）。可用性同时考虑参考图上传能力，空闲时按能上传 4 张新参考图估计。注册并发由注册成功率、耗时、近 5 分钟出图速率和“储备补齐目标时间”估算，不超过最大注册并发。最低账号数设为 0 时巡查补号不再补号。连续 3 次注册或入池验证失败后暂停新注册（默认 300 秒）。关闭自动补号会停止新注册，已被 C 接受的请求仍会核对结果并入池。

## 与注册服务的接口

- C `POST /api/integration/registrations`：Bearer 服务密钥，`request_id` 幂等。
- C `GET /api/integration/registrations/{request_id}`：完成时返回账号凭证供 B 拉取；B 按同一请求号查询，C 返回 404 时用同一请求号重新提交，不创建替代请求。
- C `GET /api/integration/status`：检查连接，不触发注册。
- B `GET /api/registration`、`POST /api/registration/settings`、`GET /api/registration/connection`：仅管理员。`GET /api/pool/status` 附带 `registration_supply`。

B 拉取凭证后导入号池并刷新验证，账号记录 `registration_request_id` 用于对账；在“任务等待资源上限”内未验证为可生图账号则记为失败。注册记录保存在数据库表 `registration_orders`，保留最近 100 条已结束记录，活跃请求不会因超时被丢弃。状态和接口不返回 C 的服务密钥。

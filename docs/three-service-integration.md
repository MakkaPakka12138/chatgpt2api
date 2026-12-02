# OpenAI Control / chatgpt2api / 注册服务联动

## 配置顺序

1. C（gpt-auto-register）启动环境设置 `REGISTRATION_SERVICE_KEY`，使用独立的随机密钥；`REGISTRATION_MAX_CONCURRENCY` 默认 3。
2. C 使用已有邮箱配置（例如 MailNest）。在 C「代理池 → 注册代理 API」保存代理源，或设置 `PROXY_SOURCE_URL`。托管注册必须配置 API 来源，每次注册开始时取一个实际节点，期间保持同一代理；手工注册仍可显式指定代理。
3. B 后台「设置 → 账号储备」填写 C 的服务根地址（例如 `http://host:8765`）和相同密钥，保存后检查连接。设置最低可用账号数、最大注册并发，然后按需要打开两个补号开关：**按需补号**（使用中发现额度不够时补）和**巡查补号**（巡检发现低于目标数时补），两者互不影响。
4. A 保留 `LOCAL_API_IMAGE_BASE_URL=http://B:13000/v1` 和 B 的访问密钥；`LOCAL_API_IMAGE_ASYNC_TASKS_ENABLED=true`。A 原有本地 API 开关、流量比例继续决定哪些任务提交给 B。
5. 部署顺序为 C、B、A。三个服务分别只运行一个调度进程；目前的本地 JSON 队列和 C 进程内注册线程不支持多个 worker 同时调度同一份数据。

配置完成并打开任一补号开关后会真实注册账号。两个开关默认都关闭，不会仅因升级代码就产生注册任务。

## 流程与状态

A 使用稳定的 `client_task_id` 提交真实的 1～4 张图片请求，携带业务任务 ID 和本组剩余图片数。B 只对尚未提交的部分作短期预测，不把本次请求重复计入需求。预测 5 分钟后失效，避免提前囤积账号。

B 异步接口沿用 `queued/running/success/error` 状态，新增 `phase`：`waiting_account`、`queued_generation`、`generating`、`cancelling`。A 查询 `GET /api/image-tasks?ids=...`；A 管理接口 `GET /local_api_image/tasks/{业务任务ID}` 可读取缓存的执行阶段（前缀仍为 A 原 API 前缀）。

B 的补号目标取以下需求的较大值，再扣除注册中数量：

```text
最低可用账号数 - 当前满足储备额度要求的账号数
ceil((待生成图片数 + 最低账号数 × 每号储备额度 - 现有可用额度) / 新号预计额度)
```

默认最低 5 个账号，每个至少剩 3 张，新号预计 25 张。可用性同时考虑当前参考图的上传能力，空闲时按可上传 4 张新参考图估计。注册成功率 80%、注册耗时 90 秒参与并发估算；新号实际额度以 B 刷新验证结果为准。最低账号数设为 0 时，巡查补号不再补号，只剩按需补号起作用。连续 3 次注册或入池验证失败后暂停新注册，默认暂停 300 秒。关闭自动补号会停止新注册，已被 C 接受的请求仍会核对结果并入池。

## 接口与凭证

- C `POST /api/integration/registrations`：Bearer 服务密钥，`request_id` 幂等，返回注册任务。
- C `GET /api/integration/registrations/{request_id}`：返回持久状态；完成时返回账号凭证供 B 拉取。
- C `GET /api/integration/status`：验证连接、查看邮箱来源和代理源是否配置，不触发注册。
- B `GET /api/registration`、`POST /api/registration/settings`、`GET /api/registration/connection`：仅管理员可用。
- B `POST /api/image-tasks/{task_id}/cancel`：按任务所属身份取消。排队任务立即取消；已开始的上游生成先结束，再进入终态，防止 A 同时切换渠道造成重复生成。

托管注册任务不再由 C 同时主动推送/导出；B 拉取完整可用凭证并验证后入池。原有手工注册的推送路径继续使用。任务状态、调度记录和普通接口不返回 C 的服务密钥。

## 恢复边界

B 持久保存任务输入，重启后恢复未开始的排队任务。已经开始但进程中断的生成标记 `execution_interrupted`，不会盲目重复消耗额度。A 的请求记录写入图片输出目录，传输失败时复用同一个远程 ID，保存图片中断后可重取同一结果。

C 重启后将尚未完成的托管注册标记失败；B 按同一请求 ID 查询结果，再按缺口创建新的注册任务。B 对未确认结束的 C 请求保留占位，网络超时不会直接创建一个替代请求。

A 保留现有异步调用链与本地 API 并发槽位；账号等待使用非阻塞轮询，但仍占一个 A 的本地任务槽位。B 的常备账号补充可降低等待时间。

`registration_orders.json`、`image_tasks.json` 与 `image_task_inputs/` 需要和 B 的持久数据目录一起保留。此版本不迁移原来缺少输入的历史未完成任务。

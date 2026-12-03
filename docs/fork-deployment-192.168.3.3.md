# 在 192.168.3.3 升级到 Go 版 fork

## 先了解

上游 v2.0.0 把系统重构为 Go，数据格式不兼容。原服务器跑的是 Python 版 fork（`STORAGE_BACKEND=json`），数据在 `data/` 的 JSON 文件和 `config.json`；Go 版使用 `config.yaml` 和数据库（默认 SQLite：`data/chatgpt2api.db`）。

本次升级用 `chatgpt2api migrate-legacy` 迁移旧数据：

| 旧数据 | 迁移方式 |
|---|---|
| `config.json` 的 `auth-key` | 写入 `config.yaml` 的 `api-key`，调用方（OpenAI Control）的密钥不用改 |
| `config.json` 的代理、调度、网络重试、注册服务、图片保留、邮箱额度、飞书告警等 | 写入 `config.yaml`；Go 版没有的项（敏感词、AI 审核、R2 备份、日志级别等）跳过并在结果里列出 |
| `data/accounts.json` | 写入数据库，保留状态、额度、上传余量、对话额度、注册单号；已隔离账号进入“异常账号” |
| `data/images` | 直接复制到 `data-v2/images`，首次打开图库时自动建立索引，缩略图按需重新生成 |
| 日志（`logs.db`、`logs.jsonl`）、图片任务、注册单 | 不迁移，原文件留在原处 |

原 `data/`、`config.json` 只读不改，回滚只需换回旧镜像。

## 已核实的部署状态（2026-12-03）

- SSH：`server@192.168.3.3`（异地组网时为 `10.73.101.38`）；部署目录：`/home/server/code/chatgpt2api`。
- 容器：`chatgpt2api`，服务名 `app`，端口 `13000:80`；运行镜像 `chatgpt2api-fork:20261127-feishu`。
- 原挂载：`./data` → `/app/data`，`./config.json` → `/app/config.json`；`docker-compose.yml` 没有 healthcheck。
- 服务器无法访问 Docker Hub，但能访问 GHCR，因此镜像由 GitHub Actions 构建。

## 1. 发布镜像

推送到 `main`（或推送 `v*` 标签）后，`.github/workflows/docker-publish.yml` 构建 linux/amd64 与 linux/arm64 镜像并推送到 `ghcr.io/makkapakka12138/chatgpt2api`，标签为 `main` 和 `sha-<7 位提交>`。fork 仓库首次使用需在 Actions 页启用工作流；镜像包默认私有，服务器需 `docker login ghcr.io`（只读 `read:packages` 令牌），或在包设置里改为公开。

## 2. 拉取镜像（原容器继续服务）

```bash
cd /home/server/code/chatgpt2api
curl -fsSL -o compose.go.override.yml https://raw.githubusercontent.com/MakkaPakka12138/chatgpt2api/main/deploy/compose.fork.override.yml
install -d -m 700 data-v2
install -m 600 /dev/null config.yaml
export CHATGPT2API_IMAGE=ghcr.io/makkapakka12138/chatgpt2api:sha-<提交>
docker pull "$CHATGPT2API_IMAGE"
```

另存为 `compose.go.override.yml`，不要覆盖原有的 `compose.fork.override.yml`。之后的 `docker compose` 命令都在设置了 `CHATGPT2API_IMAGE` 的同一个 shell 里执行，或写进部署目录的 `.env`。

## 3. 切换前检查

- 在 OpenAI Control 侧暂停提交，确认原服务没有排队或进行中的图片任务和托管注册（`data/image_tasks.json`、`data/registration_orders.json`）。
- 先复制图片，减少停机时间：`cp -a data/images data-v2/`。

## 4. 备份、停止原容器并迁移

```bash
cd /home/server/code/chatgpt2api
deploy_stamp=$(date +%Y%m%d-%H%M%S)
backup_dir="/home/server/backups/chatgpt2api-go-$deploy_stamp"
install -d -m 700 "$backup_dir"
docker tag "$(docker inspect --format '{{.Image}}' chatgpt2api)" "chatgpt2api-fork:rollback-$deploy_stamp"
docker compose stop app
tar -czf "$backup_dir/state.tgz" config.json docker-compose.yml compose.fork.override.yml data/accounts.json data/image_tasks.json data/registration_orders.json
docker compose -f docker-compose.yml -f compose.go.override.yml run --rm --no-deps \
  -v "$PWD/data:/legacy/data:ro" -v "$PWD/config.json:/legacy/config.json:ro" \
  app ./chatgpt2api migrate-legacy -config /legacy/config.json -data /legacy/data
cp -a -n data/images/. data-v2/images/
```

迁移命令会输出迁移和跳过的配置项、账号数量（新增、隔离、跳过）。`config.yaml` 已有管理员密钥时会拒绝覆盖，确需重跑加 `-force`；账号按邮箱合并，重复执行不会产生重复账号。

## 5. 启动 Go 版

```bash
docker compose -f docker-compose.yml -f compose.go.override.yml up -d --no-deps --no-build --pull never app
docker logs --tail 80 chatgpt2api
```

用原管理员密钥登录 `http://192.168.3.3:13000`，检查：号池账号数与原来一致、异常账号页有已隔离账号、号池页显示邮箱额度、设置 → 告警通知已带出飞书配置、OpenAI Control 能正常提交 `/api/image-tasks`。

## 6. 回滚

原数据未被改动，换回第 4 步打的旧镜像即可。新建 `compose.rollback.yml`：

```yaml
services:
  app:
    image: chatgpt2api-fork:rollback-实际时间戳
```

```bash
docker compose -f docker-compose.yml -f compose.rollback.yml up -d --no-deps --no-build --pull never app
```

不要同时带上 `compose.go.override.yml`，旧镜像需要原 `data/` 和 `config.json`。

## 后续升级

继续用 `docker-compose.yml` + `compose.go.override.yml`；每次发布改用新的镜像标签，备份 `data-v2/` 与 `config.yaml` 后再替换容器。

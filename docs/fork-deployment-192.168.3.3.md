# 在 192.168.3.3 升级到 Go 版 fork

## 先了解：这是不兼容升级

上游 v2.0.0 把系统重构为 Go，**不兼容历史数据，升级后需重新导入账号**。原服务器跑的是 Python 版 fork（1.8.0 结构，`STORAGE_BACKEND=json`），数据在 `data/` 的 JSON 文件和 `config.json` 中；Go 版使用 `config.yaml` 和数据库（默认 SQLite：`data/chatgpt2api.db`）。

因此本次升级：

- 给 Go 版使用新的数据目录 `data-v2/` 和新的 `config.yaml`，原 `data/`、`config.json` 原样保留，回滚只需换回旧镜像。
- 账号通过后台导入（号池 → 导入 → 账号 JSON 文件），保留刷新 token。
- 用户密钥、设置、代理池节点需要在新后台重新配置；历史日志、任务记录不迁移。原 `data/images` 下的图片可按需复制到 `data-v2/images`。
- 参考图上传缓存是内存态，换容器后重新建立。

## 已核实的原部署状态（2026-09-29）

- SSH：`server@192.168.3.3`；原部署目录：`/home/server/code/chatgpt2api`。
- 容器：`chatgpt2api`，服务名 `app`；访问地址：`http://192.168.3.3:13000`。
- 原数据挂载：`./data` → `/app/data`；原配置挂载：`./config.json` → `/app/config.json`。
- 服务器的 `config.json` 与 `docker-compose.yml` 有本地修改，需要保留。

Go 版镜像在容器内监听 80 端口（`PORT=80`）。升级前用 `docker compose config` 确认原端口映射的容器端口；若不是 80，在 `.env` 设置 `PORT` 与之一致，或调整映射。

## 1. 发布代码

本地仓库：`https://github.com/MakkaPakka12138/chatgpt2api.git`。确认要部署的分支已推送，记录提交 SHA，部署时可固定到该 SHA 便于回滚。不要提交运行数据、`config.yaml`、账号凭据或 `.env`。

## 2. 在服务器准备 fork 源码

```bash
cd /home/server/code
git clone https://github.com/MakkaPakka12138/chatgpt2api.git chatgpt2api-fork   # 已存在时改为：cd chatgpt2api-fork && git fetch && git checkout <分支或 SHA>
cd /home/server/code/chatgpt2api-fork
git log -1 --oneline
```

## 3. 准备新配置和数据目录，构建镜像

```bash
cd /home/server/code/chatgpt2api
cp /home/server/code/chatgpt2api-fork/deploy/compose.fork.override.yml compose.fork.override.yml
cp /home/server/code/chatgpt2api-fork/config.example.yaml config.yaml
install -d -m 700 data-v2
```

编辑 `config.yaml`：`api-key` 填原 `config.json` 的 `auth-key`（或在 `.env` 设置 `CHATGPT2API_AUTH_KEY`），按需填写 `proxy`、`base_url` 等。

把 `image_model_name` 设为 OpenAI Control 等调用方使用的生图模型名（原 Python 版默认 `gpt-image-2`）。Go 版默认是 `gpt-image-2.6`，同步接口 `/v1/images/*` 只接受这个名字，不一致会返回 unsupported image model；异步接口 `/api/image-tasks` 会自动映射。

```yaml
image_model_name: gpt-image-2
```然后构建（构建期间原容器继续服务）：

```bash
docker compose -f docker-compose.yml -f compose.fork.override.yml build app
```

以后每次发布改用新的镜像标签，避免覆盖之前部署的标签。

## 4. 保存旧镜像并备份

```bash
set -e
cd /home/server/code/chatgpt2api
deploy_stamp=$(date +%Y%m%d-%H%M%S)
backup_dir="/home/server/backups/chatgpt2api-$deploy_stamp"
install -d -m 700 "$backup_dir"
rollback_image="chatgpt2api-fork:rollback-$deploy_stamp"
docker tag "$(docker inspect --format '{{.Image}}' chatgpt2api)" "$rollback_image"
printf '%s\n' "$rollback_image" > "$backup_dir/rollback-image.txt"
docker compose stop app
backup_files=(data config.json docker-compose.yml)
if [ -f .env ]; then backup_files+=(.env); fi
if ! tar -czf "$backup_dir/state.tgz" "${backup_files[@]}"; then
  docker compose start app
  exit 1
fi
printf '备份目录：%s\n' "$backup_dir"
```

备份包含账号凭据和配置，存放在私有目录。新版本稳定前不要清理旧镜像或备份。

## 5. 启动 Go 版

```bash
cd /home/server/code/chatgpt2api
docker compose -f docker-compose.yml -f compose.fork.override.yml up -d --no-deps --no-build --pull never app
docker compose -f docker-compose.yml -f compose.fork.override.yml ps
docker logs --tail 80 chatgpt2api
docker inspect --format '{{range .Mounts}}{{.Source}} {{.Destination}}{{println}}{{end}}' chatgpt2api
```

确认 `/app/data` 挂载的是 `data-v2`、`/app/config.yaml` 挂载的是新 `config.yaml`，然后访问 `http://192.168.3.3:13000` 用管理员密钥登录。

## 6. 导入账号

原 JSON 存储的账号文件在原 `data/` 目录（通常为 `accounts.json`，账号数组）。Python 版记录里有 Go 版不认识或类型不同的字段，先只保留凭据字段，其余信息（套餐、邮箱、额度、上传余量）导入后由自动刷新重新获取：

```bash
cd /home/server/code/chatgpt2api
umask 077
jq '[.[] | select(.access_token) | {access_token, refresh_token: (.refresh_token // ""), id_token: (.id_token // "")}]' data/accounts.json > /tmp/accounts-import.json
jq length /tmp/accounts-import.json
```

把 `/tmp/accounts-import.json` 取到本地，后台“号池 → 导入 → 账号 JSON 文件”选择导入。文件含账号凭据，传输和留存时注意权限，导入后删除服务器和本地的临时副本。

导入后检查：账号数量一致；管理员导航有“异常账号”；号池有“上传额度”列（上游未返回时显示“未知”是正常的）。原先自动隔离的账号会作为普通账号导入，刷新时若仍失效会重新进入异常列表。

用户密钥需在“密钥”页重新创建；代理池节点、调度模式、网络重试与备用代理在“设置”页重新配置。

## 7. 恢复与 OpenAI Control、注册服务的联动

见 [three-service-integration.md](three-service-integration.md)：

- 在“密钥”页为 OpenAI Control 创建访问密钥，并更新 OpenAI Control 里 B 的访问密钥；接口地址 `/api/image-tasks` 与原来一致。
- 在“设置 → 账号储备”重新填写注册服务地址和密钥，检查连接后再打开补号开关。原 `data/registration_orders.json`、`image_tasks.json` 不迁移；升级前先确认原服务没有进行中的托管注册和排队任务（或在 OpenAI Control 侧暂停提交），避免切换时丢失。

## 8. 如需回滚

原数据未被改动，直接换回旧镜像即可。在部署目录新建 `compose.rollback.yml`（替换为第 4 步记录的标签）：

```yaml
services:
  app:
    image: chatgpt2api-fork:rollback-实际时间戳
```

```bash
cd /home/server/code/chatgpt2api
docker compose -f docker-compose.yml -f compose.rollback.yml up -d --no-deps --no-build --pull never app
```

不要同时使用 `compose.fork.override.yml`，旧镜像需要原 `data/` 和 `config.json`。

## 后续升级

继续用 `docker-compose.yml` + `compose.fork.override.yml` 启动；只执行原 `docker compose up` 会回到原镜像和原数据目录。每次升级先更新 fork 源码、改用新镜像标签、构建，备份 `data-v2/` 与 `config.yaml` 后再替换容器。

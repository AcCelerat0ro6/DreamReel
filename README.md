# DreamReel

DreamReel 是一个 AIGC 短视频平台。用户可以从不同模型和风格的作品中寻找灵感，创作者可以自由分享自己的作品、提示词和创作思路。模型榜单汇集站内公开作品及其互动数据，帮助用户发现社区正在使用的模型。

## 平台功能

- **发现灵感**。浏览最新作品、热门作品、个性化推荐和关注动态，在沉浸播放与网格浏览之间切换。支持在已加载的作品中搜索，并按模型筛选。
- **分享创作**。在创作工作室上传视频和封面，可附上模型名称、提示词或生成参数、风格标签和原作品 ID。支持保存本地文字草稿、复制提示词及分享作品链接。
- **查看模型榜单**。访问 `/models`，按综合热度、作品数或获赞数排序。榜单统计标注了模型名称的站内公开视频。[统计口径与 API](docs/model_rankings.md)
- **参与社区**。登录后可以点赞、收藏、评论、关注创作者和查看消息。公开主页集中展示创作者的作品。

## 技术架构

| 目录 / 文件 | 说明 |
| --- | --- |
| `apps/web` | React 和 Vite 前端，包含短视频播放、创作工作室和模型榜单，容器内由 Nginx 托管并反向代理 |
| `apps/api` | Go 和 Gin API，以及独立的后台 Worker |
| `Dockerfile` / `apps/web/Dockerfile` | 后端（API / Worker 多阶段构建）与前端镜像构建定义 |
| `compose.yml` / `.env.example` | Docker Compose 全栈编排配置与环境变量模板 |
| `deploy` | 传统服务器部署配置（Nginx 与 systemd） |
| `benchmarks` | 推荐、视频流、模型榜单和异步互动的性能验证 |

MySQL 保存业务数据，Redis 缓存视频卡片并维护推荐会话队列，RabbitMQ 将互动处理、视频发布和兴趣画像更新等任务交给后台 Worker。推荐会话复用已排序的候选，翻页时批量校验作品可见性，候选不足时补充队列。

## 使用 Docker 启动

项目已完整容器化，前后端服务及依赖中间件（MySQL、Redis、RabbitMQ）均通过 Docker Compose 一键编排启动，无需在宿主机手动安装 Go、Node.js、数据库、消息队列或 FFmpeg。

### 环境要求

- **Docker Engine** 与 **Docker Compose v2**（执行 `docker compose version` 可正常输出版本号）
  - Windows / macOS：安装 [Docker Desktop](https://www.docker.com/products/docker-desktop/)
  - Linux：安装 Docker Engine 与 `docker-compose-plugin`

### 容器服务说明

`compose.yml` 共编排 6 个服务，运行在独立的 Compose 内部网络中，并通过健康检查按顺序拉起：

| 服务 | 来源 / 镜像 | 职责 | 端口暴露 |
| --- | --- | --- | --- |
| `web` | `apps/web/Dockerfile`（Node 22 构建 + `nginx:1.30-alpine`） | 托管前端静态页面，并将 `/api/`、`/uploads/`、`/health` 反向代理至 `api:8080`（最大上传请求体 `1024m`） | 映射到宿主机 `${DREAMREEL_BIND_IP:-127.0.0.1}:${DREAMREEL_PORT:-8081}` |
| `api` | 根目录 `Dockerfile`（`api` 阶段，内置 `ffmpeg` / `ffprobe`） | 提供核心 HTTP API、媒体上传与访问，首次启动自动迁移数据库表结构 | 仅内部网络 `8080` |
| `worker` | 根目录 `Dockerfile`（`worker` 阶段） | 消费 RabbitMQ 异步任务（互动落库、关注流扇出、视频向量与推荐画像更新） | 仅内部网络 `9091`（`/metrics`） |
| `mysql` | `mysql:8.4` | 业务数据库，自动创建 `dreamreel` 库及应用账号（`utf8mb4_unicode_ci`） | 仅内部网络 `3306` |
| `redis` | `redis:7.4-alpine` | 缓存与推荐会话队列，开启 AOF 持久化（`--appendonly yes`） | 仅内部网络 `6379` |
| `rabbitmq` | `rabbitmq:4.2` | 异步任务消息队列（默认用户 `dreamreel`） | 仅内部网络 `5672` |

启动依赖顺序：`mysql`、`redis`、`rabbitmq` 通过健康检查 -> `api` 启动并完成数据库迁移与 `/health` 检查 -> `web` 与 `worker` 启动。

### 第一步：配置环境变量

在仓库根目录将模板 `.env.example` 复制为 `.env`（`.env` 已加入 `.gitignore`，不会被提交到 Git）：

**Linux / macOS：**

```sh
cp .env.example .env
```

**Windows PowerShell：**

```powershell
Copy-Item .env.example .env
```

编辑 `.env`，按说明填写各项配置（5 个密码和密钥均为必填项，不可留空）：

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `DREAMREEL_BIND_IP` | `127.0.0.1` | 宿主机监听地址。仅本机访问保持默认；如需局域网或服务器外部访问，改为 `0.0.0.0` 或指定网卡 IP |
| `DREAMREEL_PORT` | `8081` | 宿主机对外访问端口，可根据端口占用情况修改 |
| `MYSQL_ROOT_PASSWORD` | 必填 | MySQL `root` 管理员密码 |
| `MYSQL_PASSWORD` | 必填 | MySQL 应用账号 `dreamreel` 的密码（通过环境变量自动注入 `api` 和 `worker`） |
| `RABBITMQ_PASSWORD` | 必填 | RabbitMQ 账号 `dreamreel` 的密码（通过环境变量自动注入 `api` 和 `worker`） |
| `JWT_SECRET` | 必填 | 用户登录 JWT 签名密钥 |
| `INTERNAL_TOKEN` | 必填 | 内部服务接口鉴权 Token |

建议为 5 项密码和密钥分别生成独立的随机十六进制字符串（纯字母与数字，可避免 Compose 解析 `$` 等特殊字符引发的转义问题）：

- **Linux / macOS**（执行 5 次生成 5 个独立随机值）：
  ```sh
  openssl rand -hex 32
  ```
- **Windows PowerShell**（执行 5 次生成 5 个独立随机值）：
  ```powershell
  $b = New-Object byte[] 32; $rng = [Security.Cryptography.RandomNumberGenerator]::Create(); $rng.GetBytes($b); $rng.Dispose(); ([BitConverter]::ToString($b) -replace '-').ToLower()
  ```

> **注意**：首次启动会使用 `.env` 中的凭据初始化 MySQL 与 RabbitMQ 数据卷。请妥善保留 `.env`，后续启动继续使用同一份凭据。容器内的基础应用配置位于 `apps/api/configs/docker.yaml`，所有敏感凭据均通过环境变量注入，不会写入镜像。

### 第二步：构建并启动服务

在仓库根目录执行：

```sh
docker compose up -d --build --wait
```

参数说明：
- `-d`：后台运行所有容器。
- `--build`：基于本地源码构建 `web`、`api`、`worker` 镜像。首次构建需要拉取基础镜像并下载 Go / npm 依赖，耗时稍长；后续构建会复用镜像层与 Go 编译缓存。
- `--wait`：阻塞等待所有服务（包含数据库初始化、自动迁移与健康检查）均达到 `healthy` 状态后再返回。

### 第三步：验证与访问

查看容器运行状态，确认 6 个服务均为 `Up (healthy)`：

```sh
docker compose ps
```

按默认配置（`127.0.0.1:8081`）验证访问：
- **打开前端页面**：<http://127.0.0.1:8081>
- **检查 API 健康状态**：访问 <http://127.0.0.1:8081/health> 或执行 `curl http://127.0.0.1:8081/health`，正常返回 `{"status":"The server is running normally."}`

首次启动使用空数据库，可在页面注册账号、登录并进入创作工作室上传视频和封面。`api` 镜像已内置 `ffmpeg` 与 `ffprobe`，无需额外安装转码工具。

### 网络与远程访问配置

默认情况下，仅 `web` 服务绑定在宿主机的 `127.0.0.1:8081`，MySQL、Redis、RabbitMQ 均不向宿主机暴露端口，仅在 Compose 内部网络中互相通信。

如需从局域网或远程服务器访问：
1. 在 `.env` 中将 `DREAMREEL_BIND_IP` 修改为 `0.0.0.0`（或指定对外网卡 IP），按需修改 `DREAMREEL_PORT`。
2. 确保宿主机防火墙或安全组已放行 `DREAMREEL_PORT` 对应端口。
3. 执行以下命令使配置生效：
   ```sh
   docker compose up -d
   ```

### 日常运维与数据持久化

**查看日志：**

```sh
# 实时查看全部容器日志
docker compose logs -f

# 仅查看 API 和 Worker 日志
docker compose logs -f api worker

# 查看 API 最近 100 行日志
docker compose logs --tail=100 api
```

**代码更新后重新部署：**

```sh
docker compose up -d --build --wait
```

**重启与停止：**

```sh
# 重启全部或指定服务
docker compose restart
docker compose restart api worker

# 停止并移除容器（保留所有数据卷）
docker compose down
```

**数据持久化与清理：**

`compose.yml` 使用以下 4 个命名数据卷保存持久化数据：
- `mysql-data`：MySQL 数据库文件
- `uploads`：用户上传的视频与封面文件（挂载于 `api:/app/uploads`）
- `redis-data`：Redis AOF 持久化数据
- `rabbitmq-data`：RabbitMQ 持久化元数据与队列数据

执行 `docker compose down` 不会删除这些数据卷。如需**彻底清空全部数据并重新初始化**，可执行：

```sh
docker compose down -v
```

> **提示**：`docker compose down -v` 会永久删除数据库记录和已上传的视频与封面文件，请谨慎操作；日常备份应同步备份 `mysql-data`、`uploads` 数据卷以及 `.env` 文件。

### 常见问题排查

- **启动报错 `set MYSQL_PASSWORD in .env` 等**：尚未在仓库根目录创建 `.env`，或 5 项必填密码/密钥仍有空值。
- **端口被占用**：修改 `.env` 中的 `DREAMREEL_PORT` 为未占用端口后，重新执行 `docker compose up -d`。
- **修改 `.env` 密码后 MySQL 或 RabbitMQ 认证失败**：已初始化的数据卷不会随 `.env` 自动更新密码。请恢复原密码，或在确认可以清空数据时执行 `docker compose down -v` 后重新启动。
- **远程无法访问**：检查 `.env` 中 `DREAMREEL_BIND_IP` 是否已改为 `0.0.0.0`（或宿主机局域网/公网 IP），并确认防火墙已放行目标端口。

## 项目文档

- [传统服务器部署与启动（systemd）](docs/deployment.md)
- [API 链路说明](docs/api_chains_guide.md)
- [模型榜单与 AIGC 创作信息](docs/model_rankings.md)
- [性能测试报告](docs/performance_lab_2026-11-13.md) · [实验复跑方法](benchmarks/lab/README.md)

# 部署 VFS 会话服务

[部署总览](README.md) · [VFS 源码](../../services/vfs/) · [模型接口](model.md) · [前台协议](../protocol/README.md)

会话服务独立运行，管理会话状态、记忆、工具调用与模型适配器。前台不直接访问模型接口或持有模型密钥。下列部署步骤适用于现有的通话实现，另见[运行能力与限制](#6-运行能力与限制)。

[选入口](#1-选择工作目录) · [配实例](#2-配置独立实例) · [启动与更新](#3-校验启动和更新) · [端侧准入](#4-端侧准入) · [根目录验证](#5-从项目根验证) · [能力限制](#6-运行能力与限制)

## 1. 选择工作目录

在 [services/vfs](../../services/vfs/README.md) 选择运行入口。

**默认 Compose 仍运行 Python。** Go 服务提供独立程序，构建它不会更换正在运行的实例。两者共享 `vfs.v1` 接口，但配置、签票、就绪语义与运行目录不同。

| 入口 | 部署单元与要求 |
| --- | --- |
| [Python](../../services/vfs/app/main.py) | 项目提供的 `Dockerfile`、`compose.yaml`、`app/` 和模板。Linux 主机网络、只读根文件系统、受限临时目录和离线基础镜像 |
| [Go](../../services/vfs/cmd/vfs/main.go) | 独立可执行文件、受限运行目录、服务进程环境及可选外部 YAML。可用[构建脚本](../../services/vfs/build.sh)或 [Mac 本机容器入口](go.md#mac-desktop) |

这两种参考监听器均使用指定的私有 IPv4 地址、来源列表和 TCP 38102。并行验证请使用独立地址或隔离网络，避免抢占已有实例。其他网络入口需另行适配监听与准入。

## 2. 配置独立实例

依据部署环境提供的监听地址、允许来源和模型服务清单填写配置。地址与身份由受信部署流程提供，不从客户端请求推断。

### Python 环境与挂载

| 输入位置 | 配置项 | 用途 |
| --- | --- | --- |
| [监听模板](../../services/vfs/.env.example) → `.env` | `VFS_BIND`、`VFS_PEERS` | 填写服务可绑定的地址及允许的来源地址。后者是逗号分隔的单个地址列表，H5 走代理时使用代理来源 |
| 同一文件 | `VFS_PYTHON_IMAGE` | 预先准备的运行时镜像，含 Python 3.12、支持 `websockets.asyncio` 的 websockets、httpx、OpenSSL 命令行与 CA 证书。离线构建不安装依赖 |
| 同一文件 | `VFS_ROUTES_FILE` | 指向服务进程的模型路由配置。默认 `./routes.env`，相对路径以 Compose 所在目录为准 |
| [路由模板](../../services/vfs/routes.env.example) → 路由配置 | `MODEL_BASE`、`MODEL_ASR`、`MODEL_LLM`、`MODEL_TTS` | 含版本前缀的受信 API 基址和三段模型标识。该基址需支持[级联接口](model.md) |
| `.env` | `VFS_CASCADE_KEY_FILE` | 服务密钥文件的路径，运行时只读挂载。文件须供服务进程读取，密钥正文不进入配置模板、前台或日志 |

Python 使用同一 API 基址和服务身份访问识别、生成和合成接口。该入口不解析 Go 的 YAML 配置。

### Go 进程与路由

**Go 读取服务进程的环境。** 配置目录与权限不满足要求时拒绝使用，不自动改权限。

| 项目 | 配置或约束 |
| --- | --- |
| 监听与来源 | 注入 `VFS_BIND` 和 `VFS_PEERS`，含义同上。列表中的地址只用逗号分隔 |
| 运行目录 | `VFS_RUNTIME_DIR` 指向服务用户独占、可写的绝对目录。运行根与 `admit/` 都必须是真实目录，权限为 `0700` |
| 票据清理 | 签票时仅清理已过期且符合摘要命名的票据及兑换残留 |
| 证书与私钥 | 各实例独立保存，禁止作为静态资源发布 |

| 配置选择 | 加载行为 |
| --- | --- |
| 设置 `VFS_CONFIG` | 按 [config.example.yaml](../../services/vfs/config.example.yaml) 在仓库外准备 `config.yaml`。将 `VFS_CONFIG` 指向服务进程可读的文件路径。空值、文件不可读、无效格式或缺少任一阶段均不回退。服务可保留诊断入口，`/ready` 返回 503 |
| 未设置 `VFS_CONFIG` | 兼容旧路由环境 `MODEL_BASE`、`MODEL_ASR`、`MODEL_LLM`、`MODEL_TTS`。由 `VFS_CASCADE_KEY_FILE` 指定**进程可读的挂载路径**，未提供时读 `/run/secrets/cascade`。程序不解析 `VFS_ROUTES_FILE` 或 `routes.env` |

显式 YAML 只写端点、模型、协议、能力、时限和凭据变量名。模板的 `key_env` 分别引用 `VFS_ASR_KEY`、`VFS_LLM_KEY`、`VFS_TTS_KEY`。

部署方按真实配置注入对应变量值。各段可独立选择接口和检查方式，见[模型配置](model.md#选择路由)。密钥不写入 YAML、代码或命令行。

[Mac 部署脚本](../../services/vfs/deploy/macos.py)按[模板](../../services/vfs/deploy/gateway.env.example)读取 `VOICE_ENV_FILE` 指定的文件，默认使用 `~/.config/botinkit-voice/gateway.env`。它为 `asr`、`botinkit`、`tts` 生成同一网关下的三段配置。仅 `key_env: VFS_CASCADE_KEY` 可由显式的 `VFS_CASCADE_KEY_FILE` 提供，指定文件缺失时不改用同名环境变量。其他凭据引用维持原行为。

配置和密钥在用户目录 `~/Library/Application Support/Botinkit-Voice/gateway/` 下（目录 0700、文件 0600），只读挂载入容器，不进入镜像。它们在容器停止后仍留在本机。更换网关或密钥后需更新挂载文件并重启容器，无需改镜像。只改项目根 `.env` 不会更新挂载文件，可按 [Mac 入口](go.md#mac-desktop)移除本测试容器并重新运行 `install.sh vfs` 生成配置。卸载时先移除本测试容器，再删除该目录下的 `key` 和 `config.yaml`。服务私钥和票据摘要只留在容器临时文件系统。

Go 程序不自动读取 `.env`。若部署方使用 Compose 托管 Go，应在**自己的 Go 服务定义**中用 `env_file` 把专用私有 `.env` 注入进程，并将外部 `config.yaml` 以只读方式挂载，`VFS_CONFIG` 使用容器内路径。

仅传 Compose 的 `--env-file` 不能替代服务环境注入。原生进程由托管程序注入对应环境。

## 3. 校验、启动和更新

### Python 默认部署

以下命令针对本项目提供的 Compose 运行单元。先在已准备配置的工作目录检查参数和服务状态，避免打印展开后的配置。

```sh
docker compose --env-file .env -f compose.yaml config -q
docker compose --env-file .env -f compose.yaml config --services
docker compose --env-file .env -f compose.yaml ps vfs
```

有可用镜像时跳过构建。若已有实例在运行，先用下方健康检查核对活动通话并安排维护窗口。仅在获得相应部署授权后执行构建或启动。配置、镜像或依赖变化可能触发服务重建。

```sh
docker compose --env-file .env -f compose.yaml build vfs
docker compose --env-file .env -f compose.yaml up -d --no-deps --no-build --pull never --wait vfs
```

`/health` 检查进程和活动通话数，`/ready` 额外访问上游 `GET models`，检查清单是否包含三个已配置标识。下列两步都不发送语音。

```sh
docker compose --env-file .env -f compose.yaml exec -T vfs python -B -m app.check
docker compose --env-file .env -f compose.yaml exec -T vfs python -B -m app.check --ready
```

### Go 独立入口

在项目根准备 Go 1.22 以上工具链及 [go.mod](../../services/vfs/go.mod) 声明的依赖。以下命令构建当前平台的程序并查看版本，不启动服务。离线构建须预先备好依赖缓存。

```sh
vfs_bin="$(sh services/vfs/build.sh build)"
"$vfs_bin" version
```

构建路径为项目根的 `dist/vfs-<系统>-<架构>`。在目标主机将 Shell 变量 `vfs_bin` 设为部署的可执行文件绝对路径。按 §2 注入环境、确认端口可用及部署授权后，由托管程序运行以下前台命令。

```sh
"$vfs_bin" serve
```

从同一实例的受信环境另行检查。两条命令需要相同的 `VFS_RUNTIME_DIR`、`VFS_BIND` 和 `VFS_PEERS`，通过实例生成的 `vfs.crt` 校验 HTTPS。

```sh
"$vfs_bin" health
"$vfs_bin" ready
```

| Go 路径 | 返回与解释 |
| --- | --- |
| `GET /health` | 返回版本和活动连接数 `calls`。只验证会话入口 |
| `GET /ready` | 在健康信息上增加 `model` 各阶段本地状态与已有观测时间。配置和凭据引用有效返回 200，缺失或无效返回 503。命令行检查遇非 200 以失败退出 |

[就绪处理器](../../services/vfs/app/server/server.go)不访问模型。即使某阶段为 `unknown` 或上次请求失败，配置有效时仍可返回 200。

通过[按需检查与错误定位](model.md#按需检查与错误定位)核对实际业务路径。两种入口都应在维护窗口更新路由或凭据，启动后重验，不在回答中切换。

## 4. 端侧准入

1. 前台取得 `wss://<服务地址>:<端口>/vfs`、服务证书信任材料和设备身份。尖括号表示部署方提供的实际值。开发实例启动时会重新生成证书，应通过可信渠道刷新证书，保留地址和有效期校验。
2. 由目标实例的受信程序签发与设备绑定的一次性短票，有效期 300 秒。Python 使用[原签票模块](../../services/vfs/app/ticket.py)。
   - Go 在相同运行目录下使用 [`ticket DEVICE`](../../services/vfs/app/server/ticket.go)，签发方须把标准输出直接交给受信进程或权限受限的新文件，不向终端、网页、URL 或日志输出。两个实例的票据不能互换。
3. 浏览器只连接[同源代理](web.md)，代理检查页面来源，再以设备身份独立连接。Go VFS 在兑换前拒绝带 `Origin` 的请求。
   - 设备端如自动附加此头须先核对兼容性。握手协商 `vfs.v1`，携带匹配的 `Device-Id` 和 `Authorization: Bearer …`。
   - 失败时 403 查来源，400 查子协议，401 查票据和设备标识。
4. 按 `session.created.capabilities` 选择能力。当前支持通话模式，闭麦时仍需心跳，断线后重新领票建会话。
   - 只有声明 `supports.board_markdown=true` 时才在 `conversation.start` 中协商 `board_format=markdown`，该能力仅用于展示。

## 5. 从项目根验证

按所选入口运行本地测试。Python 对照需要 3.12，Go 依赖见 §3。保留仓库自带协议样本。测试使用隔离数据和测试对端，不连接真实模型。

```sh
(cd services/vfs && python3.12 -B -m unittest discover -s tests -v)
sh services/vfs/build.sh test
sh services/vfs/build.sh vet
```

获准后使用 [Go 文件模式](go.md)验证服务返回非零音频。同时检查鉴权、取消、回执、旧回复隔离及下一轮。模型返回、前台播放和扬声器实际出声应分别记录。

## 6. 运行能力与限制

以实际入口的 `session.created.capabilities`、逐段有效输出与前台回执核对能力。Go 构建和隔离测试不代表默认部署已经切换。

| 核对项 | 当前部署支持范围 |
| --- | --- |
| 媒体与模型 | 支持语音分轮、取消与播放回执。模型走级联接口。断线后重新鉴权、建立新会话，不能续播旧回复 |
| 会话历史 | [Python](../../services/vfs/app/dialog.py) 和 [Go](../../services/vfs/app/session/control.go) 收到匹配且原因是 `done` 的播放结束回执后，最多保留最近六轮问答。历史限于当前连接，不写入长期记忆 |
| 工具与报告 | `tools=false`。模型发出的 `display_board` 只用于展示内容。没有自定义工具或 MCP 执行器，不能生成可重开的持久报告 |
| Go 诊断 | 仅有启动提示、命令错误、本地状态及通话内指标。没有运行日志、审计存储或指标持久化。控制重放结果见[入口差异](../../services/vfs/README.md#与旧入口的行为差异) |
| 恢复与通知 | 配置模板未提供记忆存储、云同步、任务账本或通知渠道。重新连接不会恢复旧任务，不能以网页显示代替主动送达 |

[任务与通知](../architecture/actions.md)和[持久记忆](../architecture/memory.md)说明服务职责。实际接入组合和测试证据见[验收索引](../validation/README.md)。

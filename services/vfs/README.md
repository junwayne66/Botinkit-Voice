# Botinkit-Voice · VFS 会话服务

[独立部署](../../docs/deploy/vfs.md) · [模型接口](../../docs/deploy/model.md) · [会话协议](../../docs/protocol/README.md) · [前台 SDK](../../sdks/README.md)

**Go 服务是独立模块 `vfs.local/server`，接入 `vfs.v1` 客户端。** 外部模型由部署方提供。

| 范围 | 能力与限制 |
| --- | --- |
| 会话 | 设备准入、分轮、取消、播放回执、连接内有限历史 |
| 模型 | 识别支持整段或流式字幕加整句校对，语音合成按回复处理。语言模型可返回增量文本和显式聊天板事件，聊天板只展示内容 |
| 需单独实现与验收 | 通用工具、持久任务、记忆、跨会话恢复、主动通知 |

## 构建与验证

在项目根执行。需要 Go 1.22 或更新版本、[锁定依赖](go.mod)及其校验和，竞态检测还需本机支持 cgo 的编译工具。

```sh
services/vfs/build.sh verify
services/vfs/build.sh vet
services/vfs/build.sh test -count=1 -race
vfs_bin="$(services/vfs/build.sh build)"
"$vfs_bin" version
GOOS=linux GOARCH=arm64 services/vfs/build.sh build
GOOS=linux GOARCH=amd64 services/vfs/build.sh build
```

[脚本](build.sh)只设置子进程环境。`cache/go-build/` 存编译缓存，`cache/go-mod/` 存模块缓存。

优先使用 PATH 中的 Go，找不到时按数字版本选择可运行的本地稳定工具链（至少 1.22）。`verify` 先解析测试和构建所需的依赖，再校验模块缓存。

沿用 Go 的模块代理配置，按需设置 `GOPROXY`。离线复跑用 `GOPROXY=off`，空缓存需预置依赖。

程序按 `dist/vfs-<GOOS>-<GOARCH>` 区分，交叉编译关闭 cgo。两处均不保存运行数据、配置、凭据或 SQLite 库。

| 包 | 责任和回归检查 |
|---|---|
| [cmd/vfs](cmd/vfs/) | 读取服务环境、选择路由、绑定监听地址、管理实例证书及诊断命令 |
| [app/server](app/server/) | HTTPS、来源、一次性设备票和 WSS 升级。[隔离通话测试](app/server/call_test.go)使用回环 TLS、合成 PCM 和三段 HTTP 替身 |
| [app/session](app/session/) | 单连接状态机、命令去重、代次、帧节拍、取消、已播校验。与客户端共用[线协议样本](../../sdks/protocol/) |
| [app/model](app/model/) | 按阶段配置和探测，识别、SSE、展示校验与 WAV 转换。适配包不依赖会话状态机，不运行推理服务 |

## 运行边界

按[实例配置](../../docs/deploy/vfs.md#2-配置独立实例)设置受限运行目录、监听地址、允许来源和独立路由。

推荐 `VFS_CONFIG` 指向仓库外的配置，参考[无密钥模板](config.example.yaml)。仅在进程环境注入引用的密钥。

`serve` 前台运行，`health` 和 `ready` 使用实例证书查本地状态，`ticket DEVICE` 只向受保护的重定向目标发一次性票。不要在终端、命令参数、网页、URL 或日志暴露票据。

Go 的 `/ready` 不请求模型。只有用户启动通话和实际独立请求触发[按需核验](../../docs/develop/realtime.md#model-boundary)。

监听和证书分发沿用受限开发环境条件。不得在已有实例的地址及运行目录旁路试启。无公网可用性或模型真实成功率结论。

### 与旧入口的行为差异

- 可靠控制在最近 64 条内同 ID 同内容只重发 `control.ack(result=ok)`。
  - 同 ID 不同内容返回 `conflict`，低于或等于已处理最高号但已无原记录时返回 `reconcile_required`。两者都不修改会话状态、不执行命令、不挂断。
  - 接收方不能把它们当成功或换号盲重发。现有客户端未实现完整对账和续接。
- 浏览器同源检查由 H5 代理完成。Go 设备入口拒绝任何带 `Origin` 的握手，再检查设备票。部署前须确认各宿主库的实际握手行为。
- 展示参数按受限 Markdown 验证。拒绝原始 HTML、图片、引用式链接、不可见控制字符和非 HTTP(S) 链接。无效展示不进入合成。前台仍只把允许的语法映射为界面元素，禁直接解释 HTML。
- `metrics.turn` 随会话返回。Go 入口仅有启动提示和命令错误输出，未提供运行日志、持久指标或审计落盘。当前没有持久任务执行。

## Python 运行对照

现有 [Compose](compose.yaml)、[镜像定义](Dockerfile)、[监听模板](.env.example)、[路由模板](routes.env.example) 及 H5 开发代理默认发现与签票路径仍对应 Python。

其 `/ready` 会访问模型清单。见[行为对照](../../docs/develop/README.md#33-vfs-语言与常驻运行)和[运行能力与限制](../../docs/deploy/vfs.md#6-运行能力与限制)。

切换需独立验证证书、签票、真实模型与各端，并取得部署授权。

在本目录运行 `python3.12 -B -m unittest discover -s tests -v` 复核[原测试](tests/)。

[工具](tools/)的测试应核对实际调用回执与结果，见[验收标准](../../docs/validation/acceptance.md)。

### 逐帧字幕与句末校对（可选）

<a id="mac-audio"></a>
[Mac 桌面部署](../../docs/deploy/go.md#mac-desktop)使用 `VFS_MAC_LINK=1`。通过设备票验证后，每通加载一次 `/run/mac/active.json` 描述的临时桥。VFS 经固定证书的 WSS/HTTPS 和单通凭据访问宿主回环，按下表转发。原网关密钥不会转发。挂断时释放隧道和临时描述文件。

| 路径 | 处理方 |
| --- | --- |
| `/v1/audio/stream` | 外部 Zipformer，逐帧发送、增量快照 |
| `/v1/audio/transcriptions` | 外部 Qwen3-ASR-0.6B，整句校对，等待上限 1.8 秒 |
| `/v1/audio/speech` | 仅用户选定的 Mac 系统音色。在线默认音色使用原 HTTPS 网关 |

其它 Go 部署可由宿主进程注入下列变量。端点只接受回环地址及对应路径，端口可替换。模型和隧道由运行方单独提供。保持原 LLM、TTS 的配置与授权，原三段 YAML 结构可用 `asr: {}` 占位。

```sh
export VFS_ZIP_WS=ws://127.0.0.1:39180/v1/audio/stream
export VFS_QWEN_POST=http://127.0.0.1:39181/v1/audio/transcriptions
export VFS_CORRECT_TIMEOUT_MS=900
```

- 仅设置第一项即可使用 Zipformer。整句校对使用 Qwen3-ASR-0.6B，预算默认 900 ms，可配 1–5000 ms，自收齐该轮 Zipformer 结果后计。移除全部三项后重新启动该实例可恢复原路径。就绪检查不请求识别模型。
- 客户端须协商 `input_snapshots_v1` 和 `streaming`。按轮次、输入代次和递增修订号覆盖同一字幕。
  - 每包 16 kHz、单声道、PCM16LE、20 ms。Zipformer 返回含 `text`、`final` 的 JSON，`Done` 仅结束一个音频片段。
  - 附和不降音，实质接话可停止匹配的旧播报。VFS 保留最多 240 ms 弱句首，跨闭麦、输入缺口和新代次清除。
- 续说撤销未完成的校对，按同轮各段完整识别副本再校对。超时、错误、空值、繁忙或超过 30 秒则采用 Zipformer 终稿。
  - 语义规则判未完时保留草稿，健康上行累计约 5 秒有效静音后至多追问一次。数字、否定、控制等关键标记冲突时先澄清。判断采用有限规则，未覆盖所有语境。
  - 临时字幕不交给回复或工具。只有正式提交带 `asr_correction`、`zip_final_ms` 和 `correction_ms`，无提交需另计。

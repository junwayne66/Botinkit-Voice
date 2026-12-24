# Botinkit-Voice · Go 前台服务

Go 提供前台服务与同源代理。[Mac 桌面客户端](../../docs/deploy/go.md#mac-desktop)在独立窗口中复用共享界面，[原生音频引擎](deploy/macos/Audio.m)负责采播、系统语音处理与端侧 VAD。WebKit 承载界面和控制协议。模块 `vfs.local/go` 使用 Go 1.22 以上版本和 `github.com/gorilla/websocket v1.5.3`。

客户端只连接会话服务。文件模式不依赖 ALSA，管道模式由宿主提供录放进程。

[三层职责](../../docs/architecture/README.md) · [通话协议](../../docs/protocol/README.md) · [H5 同源代理](../../docs/deploy/web.md) · [可选桌面包装与采播边界](../../docs/architecture/frontend.md)

[构建和测试](#构建和测试) · [连接配置](#连接配置) · [文件试跑](#文件试跑) · [设备适配](#设备适配) · [协议边界](#协议边界)

## 构建和测试

在 `sdks/go` 下执行。离线构建要求本机已缓存依赖，`go.sum` 固定模块摘要。

`go test` 读取 [同一组跨语言向量](../protocol/) 并在本机回环临时 TLS 端口启动测试替身。无需真实令牌、麦克风、VFS 或模型。

```sh
export GOPROXY=off GOTOOLCHAIN=local
go mod verify
go test ./...
go vet ./...
CGO_ENABLED=0 go build -trimpath -o bin/vfs ./cmd/vfs
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/vfs-linux-amd64 ./cmd/vfs
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/vfs-linux-arm64 ./cmd/vfs
```

## 连接配置

[FromEnv](wire.go) 供 `cmd/vfs` 从环境读取下列参数。嵌入应用也可以直接构造 `vfs.Config`。此配置不适用于 `cmd/h5-agent`。

| 环境变量 | 用途 |
|---|---|
| `VFS_URL` | 完整 WSS 地址，路径为 `/vfs`。只给 WSS 的主机和端口时自动补齐。拒绝明文、查询参数、URL 用户信息和其他路径 |
| `VFS_DEVICE_ID` | 非空设备标识，经 `Device-Id` 请求头发送 |
| `VFS_TOKEN_FILE` | 设备令牌文件的本地路径。内容为单行令牌，建议权限 0600。程序只在建连时读取，用作 Bearer 身份 |
| `VFS_CA_FILE` | 可选的 PEM 信任证书。私有 CA 或开发自签证书使用此项，指定时只信任此文件中的根。省略时使用系统信任库 |
| `VFS_SERVER_NAME` | 可选的证书 SAN 校验名，通常留空。可指定与受信任服务证书匹配的名称，仍须通过校验 |

最低 TLS 1.2，子协议 `vfs.v1`。连接中断会结束本次调用，不保留令牌或旧音频。请通过宿主注入配置，不把实际令牌、证书或个人设置提交到版本库。

## 文件试跑

在已获授权的服务环境中，先注入上表变量，并将 Shell 变量 `input` 指向自备测试 WAV 的绝对路径。

示例使用单声道 PCM16LE、16 kHz WAV [合成输入](../../fixtures/audio/README.md)，输出路径应为可写的新文件。

确保有效语音超过后端 VAD 门限，避免在话语中间插入足以触发第二轮的长停顿。

```sh
bin/vfs -in "${input:?请指定合成测试音路径}" -out reply.wav -timeout 90s
```

程序在 `session.created` 后检查采样与通话能力，生成对话 ID，等 `conversation.started` 回显再声明上行。

每 20 ms 发送 320 样本，尾帧只送有效样本。若首轮回复在尾静音期间完成，仍按原节拍传完文件。

文件末尾自动提交，收到对应的 `control.ack` 确认成功、同一回复的 `response.done` 状态为 `completed` 且已有连续音频后，才原子替换输出。

服务端第二次发出 `turn.committed` 时明确报多轮输入错误。输入和输出不能指向同一文件。

输出为单声道 PCM16LE、24 kHz WAV。失败时保留原文件，须按退出码判定此次调用结果。单次输入和输出各限 60 秒，默认全程超时 2 分钟。仅用于单轮文件验证，不能用来证明真人通话或端到端声学延迟。

## 设备适配

宿主可以直接调用 `vfs.Call(ctx, config, mic, speaker, commands)`。

`mic` 是按实时节拍提供 16 kHz 单声道 PCM16LE 的 `io.ReadCloser`，关闭时要能解除阻塞读取。

`speaker` 实现 `WritePCM([]byte) error` 和 `Stop()`，以 24 kHz 播放。两个方法均应立即返回。

宿主负责设备权限、采样率转换、回声消除和实际播放器的清空。传入 `Mute`、`Unmute`、`Interrupt` 控制当前通话，取消上下文即挂断。

Linux 示例使用 ALSA 命令，显式启动才采音。`-pipe` 的 stdin、stdout 只承载原始 PCM，不含 WAV 头。此模式依赖 VFS 判停，输入 EOF 即结束通话。

```sh
arecord -q -t raw -f S16_LE -c 1 -r 16000 | bin/vfs -pipe | aplay -q -t raw -f S16_LE -c 1 -r 24000
```

[用户服务模板](deploy/vfs-call.service)展示了 Linux 下的进程编排。

启动参数与安装位置见 [Go 与 Mac 部署](../../docs/deploy/go.md)。

`SIGUSR1` 切换闭麦，`SIGUSR2` 打断当前回复，`SIGTERM` 挂断。外部录音器在等待连接和闭麦期间仍在运行，Go 持续读取并丢弃这段输入。

只有收到 `conversation.started` 并发出 `input_audio.started` 后才开放上行。闭麦保留下行和每五秒的心跳。开麦换代，跨越开关边界的整帧丢弃。

`response.done` 表示生成结束。若播放器仍有积压，原代次的 `output_audio_buffer.clear` 或本地打断仍会清除 Go 队列，已结束的回复不再接受迟到音频。

已经进入阻塞写入、系统管道、播放器或声卡的样本无法由 Go 撤回。普通管道没有硬件采集时间戳，宿主应按实时节拍输出，不要自行缓存再补发。

## 协议边界

- 通话模式，控制编号单调递增，媒体序号支持回绕。丢弃重复、旧代与已取消回复的音频。缺帧、时标断裂及超时会终止本次验证，避免把断点拼接为连续音频。
- 每五秒心跳，连续两次没有确认则终止。服务端当前未开放会话续接，断线后显式重开，不重发录音或提交。
- 通话中收到明确标记 `fatal: false` 的单轮错误时，设备模式保持连接，等待服务端清空失败的回复并继续下一轮。文件模式遇到单轮错误即失败。
- 文件和普通管道缺少实际播放时钟，不上报 `playback.started`、`playback.ack` 或 `playback.stopped`。后端若依赖已播回执写历史，这两种适配器不建立已播历史。

[Go 接入手册](../../docs/deploy/go.md) · [验收索引](../../docs/validation/README.md)

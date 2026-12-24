# Botinkit-Voice 会话协议（vfs.v1）

> [接口索引](README.md) · [实现与验证记录](../validation/README.md)
> 前台服务与会话服务协商能力。会话服务负责业务状态和模型适配，模型服务可独立部署。模型侧接口不改变前台的授权边界。
> 关键词"必须 / 应 / 可"分别对应 MUST / SHOULD / MAY。

[握手](#1-传输绑定) · [媒体帧](#2-媒体帧格式ws-binary) · [控制事件](#3-控制事件) · [交互时序](#4-时序) · [播放状态](#5-客户端播放状态机) · [拥塞与反例](#6-规则) · [跨连接对账](#9-换连接后的旧音频与任务回执)

## 0. 范围与原则

**适用范围。** 前台通过 `vfs.v1` 连接会话服务。级联各阶段共用控制语义，模型、网络与设备类型不参与协议版本判断。只听、唤醒和媒体续接以协商能力为准。

**并行处理。** 前台的收音、字幕与打断不等待模型或工具返回。会话服务在处理新轮对话的同时，独立管理持久记忆、工具执行与跨会话恢复。媒体连接和业务授权各自核验。

**语音与行动分开。** `turn.committed` 仅表示用户说完一轮。部分转写、播放停止与协议 ACK 均不授权执行。断线期间停止接受新动作提交，已受理任务独立继续。

取消合成、清播放器或挂断均不撤销动作。任务状态、修订、审批和回执按 [会话契约](../architecture/session.md) 查询与恢复，控制重放不派发工具。

领域名 `turnId`、`taskId`、`idempotencyKey` 在线上分别为 `turn_id`、`task_id`、`idempotency_key`，`revision` 不变。

| 连接双方 | 传输内容与条件 |
| --- | --- |
| 前台服务 ↔ 会话服务 VFS | `vfs.v1` 传 PCM 与 JSON，负责采播与控制 |
| VFS ↔ 进程内模型适配器 ↔ 模型服务 | ASR → LLM → TTS。识别只报候选，VFS 裁决话轮并控制输出 |
| VFS ↔ 持久记忆与工具执行 | 按用途授权读写，操作独立核验 |

| 原则 | 说明 |
|---|---|
| 内部事件 | 会话服务将输入、转写、回复、打断和回执转换为对应模型接口的事件。事件同名不证明行为完全一致 |
| 媒体走二进制 | 标准 WSS 媒体绑定发送二进制帧。24 kHz 单声道 PCM16 净载荷为 384 kbps，Base64 后为 512 kbps，另计 JSON 与传输开销。Opus 按协商码率计 |
| 三类一等扩展 | 播放进度（`playback.ack`）、会话续接（`session.resume`）、保活（`session.heartbeat`） |
| 能力协商 | 客户端只看 `session.created.capabilities`，不按模型名写分支 |
| epoch 防串音 | 仅 VFS 在新 `response.created` 时分配下行代次。取消只封住旧代，客户端不得自增 |
| 幂等与续传 | 上行请求带 `event_id`，可重放的下行状态带单调递增的 `server_event_seq`。媒体不补发 |

## 1. 传输绑定

| 绑定 | 媒体 | 控制 | 适用 | 说明 |
|---|---|---|---|---|
| **WSS / WS-Binary** | 一条二进制消息一帧（§2） | 文本消息（JSON） | 标准绑定 | 仅在双方选中子协议 `vfs.v1` 后发帧。未协商成功时拒绝接入，禁止猜测裸 PCM |
| **云厂商 RTC**（可选） | 厂商 RTC 音频轨道（Opus） | 厂商数据通道或自定义消息，承载同一套 JSON 事件 | 适配该媒体栈的宿主 | VFS 用厂商服务端 SDK 以授权身份入房。播放进度由服务端估算（§6 第 6 条） |
| **xiaozhi 兼容**（可选） | Opus 二进制（xiaozhi 协议 v1/v2/v3） | xiaozhi JSON（hello / listen / abort / tts / mcp） | 协议兼容设备 | VFS 侧做双向映射（§8），不改变原设备协议 |
| **Realtime 兼容**（可选） | Base64 PCM16 in JSON | OpenAI Realtime GA 事件 | 第三方客户端、联调工具 | 只用于兼容，不作主路径 |

**鉴权与传输安全**
- H5 经同源代理接入时，代理负责注入准入凭据。浏览器直接接入时，若双方协商支持短票，可在子协议或首个 `session.auth` 事件中提交有效期不超过 5 分钟的 JWT。凭据不得写入 URL。
- 设备使用 Device-Id + Token（xiaozhi 绑定沿用其 `Authorization` / `Device-Id` / `Client-Id` 请求头）。
- WSS 及其他传输均须验证对端身份，分别满足媒体时效与可靠控制要求。

### 1.1 同一连接内的交付边界

| 数据 | 交付方式 | 迟到或断线后 |
|---|---|---|
| PCM 上下行 | 按方向分别计帧，保实时性。无逐帧业务 ACK | 错过时限按缺失处理，不补发录音、不重播旧回答。首次唤醒前置段见 §2 |
| 会话与播放控制 | 模式、闭麦、提交、取消、截断、最终播放位置等有明确接收确认与去重键 | 恢复有效状态，未确认命令先对账，见 §3.1 和 §4.4 |
| 瞬时观测 | 心跳、VAD、电平、临时字幕、周期进度各取最新。终稿与最终停播单独走控制 | 可合并或丢弃，不占可重放序号，不以缺失推断用户意图 |

应用层 JSON 仍是 [WebSocket 数据消息](https://www.rfc-editor.org/rfc/rfc6455.html#section-5.6)。

在单条 TCP 连接上仅能优先调度尚未写入的消息，已排队的 PCM 会拖慢取消。端侧停播、闭麦、挂断先在本地执行，不能等服务端往返。

按 [Pipecat 的传输取舍](https://docs.pipecat.ai/client/concepts/choosing-a-transport) 将队头阻塞作为弱网对照重点。

在相同音频、网络损伤和负载下，若 WSS 限流后仍反复超出延迟或欠载目标，可选其他传输。替代路径须保持控制有序、续接、播放对账与取消语义。

## 2. 媒体帧格式（WS-Binary）

16 字节帧头，小端序，后接载荷：

| 偏移 | 字段 | 长度 | 说明 |
|---:|---|---:|---|
| 0 | `ver_type` | 1 | 高 4 位为协议版本（=1）。低 4 位为类型：`1` 上行音频，`2` 下行音频，`3` 调试用播放参考，`4` 调试用处理后音频 |
| 1 | `codec` | 1 | `0` PCM16LE，`1` Opus，`2` G.711A |
| 2 | `flags` | 1 | bit0 段首，bit1 段尾，bit2 静音/DTX 占位，bit3 含 FEC，bit4 句边界（下行，用于字幕与续播对齐），bit5 唤醒前置段（上行，见规则 1），bit6 协商后的上行语音活动标记 |
| 3 | `rsv` | 1 | 保留，填 0 |
| 4 | `epoch` | 2 | 上行为端侧采集代次，首段 0。下行为 VFS 分配的回复代次。两个方向互不比较 |
| 6 | `seq` | 2 | 每条流单独递增，允许回绕 |
| 8 | `ts` | 4 | 以采样点计的时间戳（RTP 语义），采样率由会话协商 |
| 12 | `cap_ms` | 4 | 发送方单调时钟（ms）：上行为采集时刻，下行为服务端发出时刻。用于延迟分解与 AEC 离线对齐 |
| 16 | `payload` | N | PCM 采样或单个 Opus 包 |

V1 只协商单声道 PCM16LE。上行 16 kHz，每 20 ms 为 320 样本，640 B 加头共 656 B。

下行 24 kHz，每 20 ms 为 480 样本，960 B 加头共 976 B。其余编码、调试音轨和 DTX/FEC 标志预留。

**可选端侧 VAD**。仅在服务端声明 `supports.input_vad_v1`、双方在 `conversation.start` 和 `conversation.started` 确认 `input_vad_v1=true` 与 `input_snapshots_v1=true` 后，客户端使用 bit6（`0x40`）标记本帧检测到语音。未协商时此位为零。无语音也按原节拍发 PCM。此位不代表语义结束、打断或提交。bit2 保持静音/DTX 语义。

段尾不足一帧时用 bit1 和实际载荷长度表示，有效样本数为载荷字节数除以 2，严禁把补齐字节当成有效采样。

规则：
1. 上行必须按采集回调节拍发送，不得攒批补发。**唯一例外**是唤醒前置段：FRONT 模式的首次唤醒对话开始时，端侧把"唤醒边界"（KWS 末 token 时间映射到本地采样位置后加偏移，偏移初值 80 ms，按设备标定）至当前的缓存作为连续的 bit5 帧一次性发出（保留原 `ts` 与 `cap_ms`，上限 2 s，即 100 帧），随后第一个不带 bit5 的帧标记切换到实时流。
   - 前置段长度由 bit5 帧的有效样本数决定，允许为 0。所需前置段超过 2 s 时，该段标记截断，VFS 不把可能缺首字的残句当完整指令提交，而是提示用户重说。
   - 断线后的补发仍然禁止。
2. 下行接收方必须丢弃 `epoch` 与当前值不一致的帧。
3. 按 `seq` 检测缺帧和重复，按 `ts` 定位缺失的样本范围。接收端对短缺口可补静音并淡入，规则见 §6。
   - 超长前置段或前置样本不连续时，上行在实时帧前发送 `input_audio.gap(reason=preroll_truncated)`。VFS 作废残句，等新开口，不得把截断后的首帧当作零前置。

### 2.1 方向、采样时钟与回绕

- 每条流以会话、方向、类型、代次区分。采集端在新对话、开麦、路由重启或断线恢复后换上行代次，先发送 `input_audio.started`，再发首帧。
  - 正常模式升级不换采集流。下行按 `response.created` 绑定 `response_id/item_id/epoch`，`vfs.v1` 每条回复一条连续音轨，多句不重置。重新切换连接后只接受当前连接的数据。
- 每代首帧 `seq=0`，每产生一帧加一，发送前被淘汰也占号。上行 `ts` 是重采样后首样本在本地采集时间轴的位置，可从非零唤醒边界开始。
  - 下行从该音轨 0 起算。相邻包 `ts` 增加前包有效样本数，缺口保留实际跨度。上行 `cap_ms` 取该样本对应的采集时刻，扣除重采样群延迟，不能用封包时刻代替。
- 端内用扩展整数，线上 `seq` 按 16 位、`ts/cap_ms` 按 32 位取模。以最近连续值展开，`seq` 模差为 0 是重复，大于 0 且小于半个模空间才算向前，旧帧和重复帧丢弃。
  - 50 帧/秒时 65535→0 约每 21 分 51 秒发生一次。重启或无法判断回绕时重新声明流。代次复用前换连接并清旧媒体，控制仍按完整 ID 匹配。

### 2.2 采样与旧桥隔离

| 风险 | 设计与离线检查 |
|---|---|
| 应用在采样时钟间转换，逐块舍入会造成累计误差 | 44.1 kHz 到 24 kHz 的比率为 80/147，到 16 kHz 为 160/441。跨帧保持分数相位并抗混叠，简单隔点抽取只得到 22.05 kHz。比较总样本数、音高和持续时间 |
| 带头媒体帧与裸 PCM 不可混用 | 先协商再解帧。10 秒连续上行应收到 500 个完整包、160000 个样本。旧桥若只接受裸 PCM，适配器须剥离 656 字节包的 16 字节头后再交付 640 字节有效音频，不凭长度猜测格式 |
| 设备时钟、模型时钟和线协议采样率可以不同 | `vfs.v1` 端侧从实际输入率一次转换到 16 kHz，合成适配层将实际输出统一到 24 kHz，端侧按真实渲染率播放。用 1 秒定频音核时长、音高及播放游标 |

## 3. 控制事件

### 3.1 公共信封

```json
{
  "type": "playback.ack",
  "event_id": "c-000183",
  "session_id": "s-7f3a",
  "conversation_id": "cv-31",
  "turn_id": "t-12",
  "response_id": "r-12",
  "item_id": "i-25",
  "epoch": 4,
  "ack_seq": 31,
  "position_ms": 1200,
  "played_ms": 1200,
  "buffered_ms": 100,
  "ts_ms": 28614
}
```

`ts_ms` 是发送方单调时间，仅用于本端排序诊断。会话内每个事件有独立 `event_id`，所有对话事件必须带 `conversation_id`。

非当前对话事件只推进连续接收序号或完成旧对账，不能改变当前对话。音频内容另以 `response_id + item_id + epoch` 定位。

| 确认对象 | 编号与重复处理 |
|---|---|
| 客户端状态命令 | 客户端按首次发出顺序分配单调递增的事件号（如 `c-000183`）。VFS 以 `session_id + event_id` 去重，在状态回执或 `control.ack` 中带 `ack_event_id` 和结果。重发须保持原 ID 与参数，同 ID 异参拒绝。重复只回原结果。记录过期仍保留会话内已处理的最高命令号，旧命令无记录时要求对账。鉴权、恢复握手和瞬时观测不推进此命令号 |
| 服务端可重放状态 | 会话内 `server_event_seq` 从 1 连续递增，客户端只确认已按序应用的最高值 `last_server_event_seq`，可附在心跳或 `control.ack` 中。重复只重回当前累计值，跳号时附 `gap=true` 请求补缺或快照。握手、确认本身和瞬时观测不编号，不对 ACK 再发 ACK |
| 播放进度 | 每个音频内容项共用递增 `ack_seq`。只接受更新的编号，允许丢中间进度。相同编号异值记协议错误。最终 `playback.stopped` 占最后一号、单独确认，封存后迟到周期 ACK 不能改写历史。不可用 `position_ms` 的大小判断新旧 |

### 3.2 客户端 → VFS

§3.2–3.3 按核心会话、扩展输入与观测、辅助提示区分事件类别。启用条件以能力协商和授权为准。各类事件的重放规则见 §1.1，类别不作为线上字段。

| 事件 | 关键字段 | 用途 | 事件类别 |
|---|---|---|---|
| `session.auth` | `token`（短期 JWT） | 不便使用子协议时，连接后首个事件携带令牌。未鉴权前其他事件一律拒绝 | 核心 |
| `session.update` | `profile`、`input_audio_format`、`output_audio_format`、`turn_detection{mode, eagerness}`、`brain{type, model, voice}` | 建会后配置。变更下一轮生效 | 核心 |
| `conversation.start` | `conversation_id`（客户端生成）、`trigger: wake/call`，唤醒时附 `wake_word`、`wake_boundary_ts` | 新对话等待回显同一 ID 的 `conversation.started` 后发流。等待期仍在本地采集，首次唤醒允许一次前置段。原地升级沿用 ID 发 `trigger: call`，不重发前置音频 | 核心 |
| `conversation.end` | `reason: hangup/local_timeout` | 用户点挂断，或端侧兜底超时。语音结束（`exit_phrase`）预留，v1 不用 | 核心 |
| `input_audio.started` / `input_audio.gap` | `epoch`、`first_ts`、`reason`，缺口附 `missing_samples` 或 `unknown` | 声明上行流起点或首个缺失样本。闭麦、重启或超限导致的断点不算正常停顿 | 核心 |
| `input_audio_buffer.commit` / `.clear` | — | 调试用手动提交或清空临时输入，不授权动作 | 核心 |
| `input_audio_mute.commit` / `input_audio_unmute.commit` | — | 闭麦 / 开麦。闭麦期间停传麦克风音频，保留心跳与下行，不做语音打断与唤醒词检测。开麦后从新采样开始，不回放闭麦期间的缓存 | 核心 |
| `output_audio.voice` | `voice` 取自已声明的 `capabilities.output_audio.voices` | 可在 `conversation.start` 选初始音色并由 `conversation.started` 回显。通话中变更由 `control.ack` 确认，已启动的回复保持原音色，下条回复生效 | 扩展 |
| `input_audio.meta` | 约 10 Hz：`vad_prob`、`rms_dbfs`、`snr_db`、`double_talk`、`erle`、`clipping`、`playing` | 端侧声学元数据旁路，供判停、门控与排障 | 扩展 |
| `aec_stats` | 1 Hz：`erle`、`erl`、`delay_ms`、`divergent`、`residual_likelihood` | 来自 APM `GetStatistics`。服务端回声门控与降级 | 扩展 |
| `barge_in.local` | `stage: stop`、`reason`、目标回复与代次、两个游标 | 仅报告本地明确停播。VAD 和附和不发停播控制 | 核心 |
| `response.cancel` | `response_id`、`epoch`、`reason` | 终止指定回答的生成与播放。麦克风与后续输入继续，已受理任务独立运行 | 核心 |
| `playback.ack` | `ack_seq`、`position_ms`、`played_ms`、`buffered_ms` | 每 40 ms 一次，暂停和续播时立即上报。游标反映输出端进度，见 §6 第 5 条 | 核心 |
| `playback.started` | `client_ts_ms`、`method: output_latency/output_timestamp/loopback`、`error_ms` | 记录首声，周期 ACK 不代替首声。未起播不发 | 核心 |
| `playback.stopped` | `ack_seq`、两个游标、`reason: done/flush/interrupt/hangup/disconnect`，停播时点见 §3.5 | 终态即时上报，离线暂存。未起播则两个游标均为 0 | 核心 |
| `conversation.item.create` | `text` | 文本输入（调试、打字、扫码） | 扩展 |
| `speaker.enroll` | 音频片段或嵌入 | 目标说话人注册保留事件。默认禁用，不授予身份或记忆访问权，受[身份规则](../architecture/identity.md)约束 | 扩展 |
| `session.heartbeat` | `t` | 每 5 s 一次（闭麦时照常发送），连续 2 次无回执判定断线 | 核心 |
| `session.resume` | `session_id`、`resume_token`、`last_server_event_seq`、`conversation_id`、`muted`、`outage_ms`、`outage_source: socket_error/heartbeat/estimated/rotation`、`outage_error_ms` | 失联后请求恢复或主动换连接。先判断资格再同步，见 §4.4。已挂断直接补结束通知 | 核心 |
| `session.close` | — | 优雅关闭，等服务端确认后再断开 | 核心 |

### 3.3 VFS → 客户端

| 事件 | 关键字段 | 用途 | 事件类别 |
|---|---|---|---|
| `session.created` | `session_id`、`resume_token`、`capabilities`、`profile`，恢复握手附 `resumed` | 首次建会或获准恢复，恢复握手本身不驱动播放 | 核心 |
| `session.snapshot` / `session.ready` | `base_server_event_seq`、当前对话状态 | 控制历史不足时用快照重置进度。对账完成后 `ready` 才开放新流，见 §4.4 | 核心 |
| `session.updated` / `profile.updated` | 生效配置与版本 | 配置回执 | 核心 |
| `conversation.started` | `conversation_id`（回显客户端生成的 ID）、`mode`、`policy`、`idle_timeout_s`、`config_version` | 对话开始，本段对话的空闲时长与配置版本在此固定 | 核心 |
| `conversation.response_policy` | `policy: normal/listen_only`、`turn_id`、`revision` | T 依据最终文本确认进入或解除只听后，由 VFS 发出可重放的状态更新。仅更新回答策略，见 §3.6 | 核心 |
| `conversation.idle_timer` | `conversation_id`、`state: running/paused/reset/stopped`、`remaining_ms` | 唤醒对话的计时状态变化时发送。第一次 `running` 在 VFS 消费完前置段、首次进入聆听时发出（若用户已在说指令，先处理该轮），以服务端状态转换时刻为起点。端侧在 `running` 期间按本地单调时钟刷新显示，`paused` 时冻结，到期只由 VFS 判定 | 核心 |
| `conversation.updated` | `conversation_id`、`mode: call`、`idle_timeout_s: 0` | 唤醒对话升级为通话的回执。`conversation_id` 不变，空闲计时停止 | 核心 |
| `conversation.idle_warning` | `remaining_s` | 可选推送。主屏按 `idle_timer` 自行显示最后 30 秒，无需等待此事件 | 辅助提示 |
| `conversation.ended` | `reason: idle_timeout/hangup/local_timeout/resume_expired/error` | 结束后停止上行并回到待机。`resume_expired` 表示断网超窗，不计为用户挂断。`max_duration` 保留，模型或连接寿命到期不结束通话 | 核心 |
| `interaction.updated` | `idle_timeout_s`、`closing_prompt`、`config_version` 等 | 后台修改交互配置后推送。从下一段唤醒对话生效，进行中的对话不受影响 | 核心 |
| `session.heartbeat_ack` | `t`、`rtt_ms` | 保活与 RTT | 核心 |
| `input_audio_buffer.speech_started` / `.speech_stopped` | `audio_start_ms` / `audio_end_ms` | 声学活动边界，仅供候选判断，不代表语义完成或已确认打断 | 核心 |
| `turn.candidate` | `level`、`p_eot`、`p_audio`、`p_text`、`silence_ms` | 判停过程（调试、Demo 曲线） | 扩展 |
| `turn.committed` | `turn_id`、`revision`、`trigger`、`input_epoch`、`last_speech_ts`（上行最后语音样本）、`server_eot_ms` | 标识当前轮次的语音提交点，定位首声计算的采集帧。不能用作工具执行凭据 | 核心 |
| `conversation.item.input_audio_transcription.delta` / `.completed` | `turn_id`、`revision`、`text` | 临时字幕可替换，旧修订不得覆盖新修订。终稿也须另过动作审批与提交条件 | 核心 |
| `response.created` | `response_id`、`item_id`、`epoch` | 新输出开始，客户端切换下行代次。自然追问独占回复标识和代次，关联未完草稿，无须也不得为此发出用户终稿或 `turn.committed` | 核心 |
| `response.output_audio_transcript.delta` | `delta`、`audio_offset_ms`（可选） | 助手字幕。有偏移时可按播放进度高亮 | 核心 |
| 二进制下行帧 | §2 | 助手音频 | 核心 |
| `response.output_audio.done` / `response.done` | `status: completed/cancelled/truncated` | 回复结束 | 核心 |
| `barge_in.decision` | `response_id`、`epoch`、`action: stop`、`reason`、`confirm_server_ms` | 确认实质接话后定向停播。候选期间以原音量继续播放 | 核心 |
| `output_audio_buffer.clear` | `response_id`、`epoch` | 立即停止该代，重复 stop / clear 只产生一次最终位置 | 核心 |
| `conversation.item.truncated` | `item_id`、`audio_end_ms`、`kept_text`（可选）、`alignment: word/estimated/unknown` | 截断回执，字幕划掉未播部分。后端无原生截断时 `alignment` 标明是本地估算 | 核心 |
| `metrics.turn` | 见 §3.5 | 逐轮延迟分解 | 核心 |
| `error` | `code`、`message`、`retryable`、`fatal` | 错误 | 核心 |

### 3.4 能力协商示例

```json
{
  "type": "session.created",
  "event_id": "s-000001",
  "ts_ms": 15801,
  "session_id": "s-7f3a",
  "resume_token": "…",
  "capabilities": {
    "input_audio": { "codecs": ["pcm16"], "sample_rates": [16000], "chunk_period_ms": 20 },
    "output_audio": { "codecs": ["pcm16"], "sample_rate": 24000 },
    "turn_modes": ["FRONT"],
    "interaction_modes": ["call", "wake"],
    "response_policies": ["normal", "listen_only"],
    "requires_continuous_uplink": false,
    "supports": {
      "barge_in": true, "playback_ack": true, "truncate": true, "session_resume": true,
      "text_input": false, "tools": false, "aec_reference": false, "speaker_enroll": false
    },
    "max_session_s": 3600
  },
  "profile": { "id": "desk-near+cascade+wake", "version": 1 }
}
```

示例中的 `"tools": false` 仅表示此连接未开放工具能力。服务端的工具注册、授权与执行遵守[行动契约](../architecture/actions.md)。

能力声明仅可包含双方支持的特性。级联识别要求持续上行时，声明 `requires_continuous_uplink: true`，客户端不得因本地 VAD 停发。闭麦、挂断和断线的停传优先。

### 3.5 逐轮指标

| 指标 | 口径 |
|---|---|
| 用户说完到首声（E2E 主指标） | VFS 在 `turn.committed` 中给出最后语音样本的上行位置 `last_speech_ts`。端侧找到包含该样本的帧，按帧内偏移换算本地采集时刻：`t_end = cap_ms + 1000 × (last_speech_ts − frame_ts) / sample_rate`（`cap_ms` 为该帧首样本的采集时刻）。E2E = `playback.started.client_ts_ms − t_end`。只用端侧时钟，不与服务端时间相减。端侧出声估计用回环录音校准。VAD 尾点偏晚会低估 E2E，离线验收改用独立标注的语音终点 |
| 服务端处理 | 对应尾帧到达 VFS 至首个下行帧发出的服务端时间差，包含判停等待。与之重叠的预取只计一次。另记"尾帧到达 → 提交"（`server_eot_ms`） |
| 传输与播放 | 同一轮"端侧 E2E − 服务端处理"，包含尾帧封包、上下行与播放排队。逐轮相减后再取 P50。单向分段在时钟未映射时标"未知" |
| 级联分段 | `asr_final_ms` / `llm_ttft_ms` / `tts_ttfb_ms`，均为服务端时间差 |
| 接话至数字停播 D2b | 标注有信息量的近端语音起点 → 旧回复最后有效非静音渲染样点。同一时钟对齐。先附和再接话时从实质内容开始计，单列漏停、缺测和候选期间误降音 |
| 确认取消 D2c | 同一实质接话起点 → VFS 仲裁并发出生成取消 `confirm_server_ms`。必须用共同校准时间轴或时钟映射并记录误差，不能直接减两台机器的时钟。只有端侧确认到达时间时另列为代理量 |
| 实际停播 D2a | `stop_rx_client_ms` 取首个有效 stop / clear 到达或本地停播动作。记录最后有效输出样本 `last_audible_client_ms` 及进入静音的 `silence_client_ms`。本地停播耗时为后者减去触发时点，含淡出与硬件余音。触发前已静音或未起播单列，另报实质接话起点至真实静音 |
| 网络 | `underruns`、`rtt_ms`、`jitter_ms` |

所有输出时点附 `method` 与校准误差，实体验收用同步回环。

Web 若能用 [getOutputTimestamp](https://developer.mozilla.org/en-US/docs/Web/API/AudioContext/getOutputTimestamp) 将渲染样本映射到设备输出时刻，不再重复扣 [outputLatency](https://developer.mozilla.org/en-US/docs/Web/API/AudioContext/outputLatency)。

仅有写入进度时，按实际输出路径校准排队与设备延迟，无法观测的额外音频链路标为估计或缺测。时标回绕先展开，找不到同代采集帧不填首声。端到端延迟报告 P50、P90、P95、分母与无首声条数。

验收：在同一条 trace 上把服务端时钟平移 60 s，或把 ACK 延后 80 ms，E2E 结果不变。单独增加 500 ms 判停等待，首声相应变晚而传输段不变。

### 3.6 交互模式与后台配置

| 规则 | 内容 |
|---|---|
| 模式 | `call` 模式，由用户发起和挂断。可选 `wake` 模式由配置的唤醒词启动，空闲超时结束，可按用户操作升级为通话 |
| 空闲计时 | 只用于唤醒对话，服务端权威：从首次聆听开始计时。用户说话、思考、播放期间暂停并冻结剩余时长。有效语音输入按本段固定时长清零 |
| 端侧兜底 | **只在唤醒对话中启用**：断网或收不到服务端事件时，端侧按 `idle_timeout_s + 10 s` 自行结束并回到待机。电话通话断网时保持通话并尝试续接 |
| 设计默认值 | `interaction.wake.idle_timeout_s` 为 180 秒。只约束启用该策略的唤醒模式 |
| 设备覆盖 | 后台接口按设备覆盖，持久化后经 `interaction.updated` 推送 |
| 模式切换 | 由用户操作触发：待机或唤醒对话中点 Call 进入通话。挂断或空闲超时后回到待机。后台不切换模式 |
| 回答策略 | 独立于 `wake/call`。新对话默认 `normal`，原地升级及合法续接保留。进入 `listen_only` 后停当前回答、撤回未提交候选，禁止自动发声、调用新工具或发起任务。已受理任务继续，回执静默保存。解除时不补执行历史指令 |
| 只听时的输入 | 开麦时继续接收语音，允许唤醒词、控制词和解除只听指令识别，空闲规则不变。闭麦仍停采、停传并禁用语音控制。挂断始终有效 |

后台管理接口（HTTPS，管理员鉴权，与设备通道分离）：

| 方法与路径 | 作用 |
|---|---|
| `GET /admin/v1/interaction/defaults` | 读取配置文件中的默认值（只读） |
| `GET /admin/v1/devices/{device_id}/interaction` | 读取设备生效配置（默认值 + 覆盖项） |
| `PUT /admin/v1/devices/{device_id}/interaction` | 按基准 `config_version` 覆盖 `idle_timeout_s`、`closing_prompt` 等。时长限 10–3600 秒，后台不可设为通话用的 0。成功返回新版本，下一段唤醒对话生效。版本冲突先刷新差异 |
| `DELETE /admin/v1/devices/{device_id}/interaction` | 按基准版本删除覆盖，恢复默认。冲突和生效时机同上 |

## 4. 时序

![通话中的话权、封稿与任务交接，后续各表逐条列出线上事件](../architecture/figures/02-时序.svg)

上图说明业务流程。下表只列对应场景的协议事件。

**时序表读法。** 各分支只走满足条件的行。→ 表示发送，⇢ 表示返回或下行事件，× 表示断开或丢弃。具体确认要求以事件定义为准。

### 4.1 确认打断与截断（FRONT 模式）

| 步骤 | 事件方向 | 内容与结果 |
| --- | --- | --- |
| 1 | 模型服务 ⇢ VFS | 回复音频 |
| 2 | VFS ⇢ 客户端 | 下行帧 epoch=4 |
| 3 | 客户端 ⇢ VFS | playback.ack played_ms=1200 |
| 4 | 用户 → 客户端 | 开口 |
| 5 | 客户端 → VFS | 继续上行，以原音量继续播放 |
| 6 | VFS 本地处理 | 近端声学与局部语义确认接话，封住旧下行 |
| 7 | VFS → 模型服务 | 取消匹配的生成和合成，不等待返回 |
| 8 | VFS ⇢ 客户端 | barge_in.decision action=stop confirm_server_ms |
| 9 | VFS ⇢ 客户端 | output_audio_buffer.clear epoch=4 |
| 10 | 客户端 本地处理 | 8 ms 淡出并清空 epoch 4，收音与上行继续 |
| 11 | 客户端 → VFS | playback.stopped response_id epoch=4 played_ms=1460 position_ms=1460 |
| 12 | VFS 本地处理 | 下一轮读取历史前，核对渲染证据，最多保留 1460 ms 内可对齐前缀 |
| 13 | VFS ⇢ 客户端 | conversation.item.truncated kept_text |
| 14 | VFS ⇢ 客户端 | 新轮语义完整且允许回答后 response.created epoch=5（只由 VFS 分配） |
| 15 | 模型服务 × VFS | 旧回复的迟到音频被丢弃 |

### 4.2 附和后继续接话

| 步骤 | 事件方向 | 内容与结果 |
| --- | --- | --- |
| 1 | 客户端 → VFS | 播放中持续上行，用户说“嗯” |
| 2 | 说明 · 客户端 / VFS | 纯附和，不改增益、不暂停、不换代 |
| 3 | 客户端 → VFS | 用户继续说“不过明天我没空” |
| 4 | VFS 本地处理 | 核对近端来源与新增内容，确认接话 |
| 5 | VFS ⇢ 客户端 | 定向 stop 和 clear，见 §4.1 |
| 6 | 说明 · 客户端 / VFS | 保留同轮输入，继续收音，独立判断何时说完 |

### 4.3 播报中接话与同轮续说

| 次序 | 方向 | 事件、归属与处理 |
| --- | --- | --- |
| 1 | 前台 → VFS | 开麦期间按 20 ms 节拍上行。旧回复播放中继续采集 |
| 2 | ASR → VFS → 前台 | 同轮新快照替换字幕。听到声音只产生候选，附和、回声和噪声不降音、不停播 |
| 3 | VFS → 前台及模型适配器 | 确认实质接话即按 §4.1 清除匹配的旧播报，取消旧生成与合成，不等待封稿或取消回执 |
| 4 | 前台 → VFS | 按回复与代次回报实际停播及已播范围。迟帧不复播，上行与已受理任务继续 |
| 5 | VFS | 语义未完保留草稿，续说更新修订并作废旧校对。普通模式面向助手、连续有效静音默认约 5 秒时可追问一次。只听或明确等待时不催 |
| 6 | VFS → 模型适配器 | 校对后复核表达和版本，只为当前终稿提交一次。按意图独立裁决答复和行动。ASR 段末不能单独触发两者 |

### 4.4 断线续接

| 条件或并行分支 | 事件方向 | 内容与结果 |
| --- | --- | --- |
| 共用 | 客户端 × VFS | 失去连接 |
| 共用 | 客户端 本地处理 | 停播、清缓冲、留最终游标和闭麦状态 |
| 共用 | VFS 本地处理 | 使未提交的残句与旧媒体失效，保留控制状态 |
| 共用 | 客户端 → VFS | 新连接完成鉴权 |
| 已在离线期间挂断 | 客户端 → VFS | conversation.end 原对话 ID 和挂断事件 ID |
| 已在离线期间挂断 | VFS ⇢ 客户端 | 确认结束或已终止，不恢复通话 |
| 仍需通话 | 客户端 → VFS | session.resume outage_ms muted last_server_event_seq=812 |
| 仍需通话 / 资格有效且有原会话 | VFS ⇢ 客户端 | session.created resumed=true 同一 session_id |
| 仍需通话 / 资格有效且有原会话 | 客户端 → VFS | playback.stopped 对账或明确无更多证据 |
| 仍需通话 / 资格有效且有原会话 | VFS 本地处理 | 按确认位置截断，锁定恢复点 |
| 仍需通话 / 资格有效且有原会话 | VFS ⇢ 客户端 | 从 813 起重放状态，缺记录则下发快照 |
| 仍需通话 / 资格有效且有原会话 | VFS ⇢ 客户端 | session.ready 同一 conversation_id |
| 仍需通话 / 资格有效且有原会话 | 客户端 本地处理 | 回到聆听或保持闭麦，播放器空闲 |
| 仍需通话 / 超窗 | VFS ⇢ 客户端 | conversation.ended reason=resume_expired |
| 仍需通话 / 超窗 | 客户端 本地处理 | 清空字幕，通话可重拨或回待机 |

1. **资格。** 端侧在同一单调时钟上计算 `outage_ms = 首次探测可达 − 首次可确认失联`，不含鉴权和恢复耗时。
   - ≤30000 ms 可申请续接，>30000 ms 超窗。服务端从发现断线起保留状态 60 s，不能据此扩大续接窗口。无通知停流标明估计来源和误差。
   - 测试台独立记录真实断流、发现、恢复可达、请求、可用五个时点。网络恢复到可用的目标另计 ≤5 s。
2. **对账。** 鉴权后校验会话归属与恢复资格，未完成之前不开放媒体和动作提交。若本地已挂断或唤醒模式已触发本地兜底，用原 ID 和原会话凭据补结束通知，不经过恢复播放路径。
   - 结束与恢复交叠时本地结束意图优先，迟到的恢复消息不能重启采集。两端闭麦状态不一致时保持闭麦，待用户主动开麦。已超窗或已清理的旧会话不能因重复请求重建。
   - 若在窗口内异常丢失服务端状态，明确报告 `resume_unavailable` 并计续接失败，禁止伪造成功。
3. **补缺。** `last_server_event_seq` 为客户端已连续应用的最高序号，重放从下一条开始。
   - 若 813 是旧 `response.created`，只核销序号与旧回复结果，不进 Buffering。
   - 若 813 已淘汰或恢复时仍有空洞，停止增量应用，VFS 用 `session.snapshot` 给出一致的 `base_server_event_seq`、对话 ID、模式、回答策略 `policy`、配置版本、剩余计时、闭麦、已终止回复及已播边界。
   - 原子替换后只接收基准之后的事件。握手、快照、`session.ready` 本身不消耗重放序号。恢复屏障前的旧控制不触发播放、执行动作或重播提示。
4. **连接换新。** 达到协商寿命前在静音间隙执行 `outage_source=rotation` 的受控交接，先建新连接再切换唯一媒体写入方。保留逻辑对话和已确认状态，旧连接随后失效。换新失败按实际失联处理。新对话与跨通话任务找回不复用这条临时续接记录。

### 4.5 唤醒模式生命周期

| 步骤 | 事件方向 | 内容与结果 |
| --- | --- | --- |
| 1 | 用户 → 前台服务 | 说出配置的唤醒词 |
| 2 | 前台服务 本地处理 | KWS 命中，播放提示音 |
| 3 | 前台服务 → VFS | conversation.start trigger=wake conversation_id wake_boundary_ts |
| 4 | VFS ⇢ 前台服务 | conversation.started idle_timeout_s=180 config_version |
| 5 | 前台服务 → VFS | input_audio.started 后一次性发送 bit5 前置段（可为 0 帧） |
| 6 | 前台服务 → VFS | 实时帧（含连说指令） |
| 7 | 说明 · VFS | 判停、级联、播放，见 §4.1 |
| 8 | 说明 · VFS | 首次进入聆听即开始空闲计时。说话、思考、播放时暂停 |
| 9 | 说明 · VFS | 180 s 内无有效语音输入 |
| 10 | VFS ⇢ 前台服务 | conversation.ended reason=idle_timeout |
| 11 | 前台服务 本地处理 | 立即停止上行 |
| 12 | VFS ⇢ 前台服务 | 结束提示音频（可选，单独播放，不影响计时） |
| 13 | 前台服务 本地处理 | 回到待机，只跑 KWS |

### 4.6 唤醒对话中点 Call：升级为通话

| 步骤 | 事件方向 | 内容与结果 |
| --- | --- | --- |
| 1 | 说明 · 前台服务 / VFS | 唤醒对话进行中，空闲计时在走 |
| 2 | 用户 → 前台服务 | 点 Call |
| 3 | 前台服务 → VFS | conversation.start trigger=call |
| 4 | VFS ⇢ 前台服务 | conversation.updated mode=call idle_timeout_s=0 |
| 5 | 说明 · VFS | 同一 conversation_id，上下文保留，空闲计时停止 |
| 6 | 用户 → 前台服务 | 点挂断 |
| 7 | 前台服务 本地处理 | 淡出停播，停止上行 |
| 8 | 前台服务 → VFS | playback.stopped + conversation.end reason=hangup |
| 9 | VFS ⇢ 前台服务 | conversation.ended reason=hangup |
| 10 | 说明 · 前台服务 | 回到待机，等待配置的唤醒词 |

## 5. 客户端播放状态机

| 当前状态 | 触发条件与处理 | 转入状态 |
| --- | --- | --- |
| 初始 | 进入 | `Idle` |
| `Idle` | response.created（VFS 分配 epoch） | `Buffering` |
| `Buffering` | 达到起播水位 | `Playing` |
| `Buffering` | 匹配的 stop、cancel、clear 或挂断 | `Flushed` |
| `Buffering` | 未达水位但该回复音频已全部到达 | `Draining` |
| `Draining` | 排空短音频 | `Idle` |
| `Draining` | 匹配的 stop 或 clear、手动停播或挂断 | `Flushed` |
| `Playing` | 接话待确认或纯附和，原音量继续播放 | `Playing` |
| `Playing` | 下溢，标记缺口并重新缓冲 | `Buffering` |
| `Playing` | 匹配的 stop 或 clear、手动停播或挂断 | `Flushed` |
| `Playing` | response.done 且缓冲播完 | `Idle` |
| `Flushed` | 上报 playback.stopped | `Idle` |

断线时，从 Buffering、Playing、Draining 任一状态直接停播清空，保存最后确认位置并回 Idle。旧媒体不会因为控制状态恢复而自动出声。

起播前取消（例如只缓冲了 40 ms、未达 60 ms 水位）时，回报原 `response_id`、原 `epoch`、`played_ms = 0`，历史为空。

`output_audio_buffer.clear` 必须带 epoch，只清空该 epoch 的回复。迟到的旧 clear 不得清空新回复。

同一回复跨包连续解码和重采样。淡入淡出仅用于起停或真实断点，正常帧边界保留样点、滤波状态和相位。下溢后的重新缓冲保留已证实前缀。取消时清除该代待播、排程与转换状态。

详见[前台播放与取证](../architecture/frontend.md#acceptance)。

| 设计参数 | 低抖动通道 | 高抖动通道 | 可选压缩音频适配 |
|---|---|---|---|
| 起播水位 | 60 ms | 120 ms（按到达抖动 P95 自适应） | 60–120 ms |
| 淡出 / 淡入 | 8 ms / 3 ms | 同左 | 同左 |
| 欠载处理 | 插静音并淡入。连续欠载时上调水位 | 同左 | Opus PLC |
| 下行领先上限 | 1 s | 1 s | 1.2 s（xiaozhi 解码队列上限） |

## 6. 规则

1. **保活。** 端侧每 5 s 发心跳，闭麦照常。连续两次无应答判定断线，socket 错误立即判定。服务端仅对正在持续上传的通话用 3 s 停流标记疑似中断，闭麦不算。中断期间作废未提交的输入，不能推断说话结束。资格与恢复顺序见 §4.4。
2. **断点。** 20 ms 是媒体节拍。对已过播放或处理期限的迟到包，直接丢弃并记缺失。上行短缺口保留缺失范围，受影响的词句不直接作为动作参数。无法确认完整性则丢弃本句、提示重说。下行缺口不拼接为连续已播，必要时结束该回答并标记截断。
3. **上行节拍。** 开麦时播收并行，接话候选不干预播放或采集。VFS 默认保留同输入代次连续 240 ms 识别前导，在内存中按样本位置去重，不改变端上节拍，与首次 FRONT 唤醒的 bit5 前置段分开。
   - 闭麦、断流、换代或缺口清空前导。只有模型维持节拍需要时才补带缺失标记的静音。补零、丢包、重复帧、闭麦和断线均不能推进判停或[未完句追问](../architecture/subtitles.md#接话与说完分别判断)。
4. **流控。** 以最新有效进度管控已发送未播量，阻塞时先停推和取消过期输出，不停收本轮新语音。各队列见 §6.1。
5. **播放证据。** `position_ms` 是当前媒体游标，允许回退。`played_ms` 是从头连续有效输出到的最远位置，只增不减，不跨越缺失音频。
   - 欠载补静音、暂停、重复播放均不增加有效范围。VFS 在下一轮读取历史前，取可验证的最终连续已播位置和完整媒体长度的较小值作为截断上限。
   - 最终报告缺失或只有排程估算时用最后确认的连续前缀，完全无证据则留空。
   - 字级对齐优先，缺字级时间时按句内有效时长比例估计并标 `alignment=estimated`，估计只用于临时字幕，缺乏可证实的字级边界时历史只留完整已播句。首包、生成完毕和写入扬声器队列均不能代替实际输出。
6. **RTC 绑定（可选）。** 无端侧进度时只能估算推送与排队。区间缓冲等待 `1000 × ΔjitterBufferDelay / ΔjitterBufferEmittedCount` 仅用于诊断，分母为零记缺测。
   - 服务端估计不得当作已播历史证据。若备选不能提供可信输出位置，就不能声称等价替换。
7. **重试。** 只有在去重记录仍有效且原命令仍适用时，才能原 ID 重发。去重过期、收到旧 ID 或不确定时查状态，禁止盲重放输入、提交、开始通话或已执行的工具。协议的接收确认不能证明任务完成。
8. **错误处理。** 连接级故障与后端业务错误分开。连续 3 次可恢复的语音服务失败提示重说，通话保持，唤醒对话恢复聆听并继续计时。不可恢复错误以 `reason=error` 结束。

| 码段 | 含义 | 客户端动作 |
|---|---|---|
| `4xx-auth` | 鉴权失败、令牌过期 | 刷新令牌后重连 |
| `4xx-format` | 格式或节拍违规 | 修正参数。不重试同一请求 |
| `4xx-capability` | 请求了后端不支持的能力 | 按 `capabilities` 降级 |
| `5xx-backend` | 本轮后端异常 | 保留有效连接，按可恢复性处理。丢弃规则仅适用于失效回复的模型文本与 TTS 音频。已受理任务的终态由独立适配器按 task_id / operation_id 对账，不受旧 response_id、连接或 epoch 过滤，不触发旧播报，见 [§9](#9-换连接后的旧音频与任务回执) |
| `5xx-overload` | 限流或过载 | 退避并提示用户 |

### 6.1 排队与拥塞

按单路配置。设计参数为前置段上限 2 s、低抖动起播 60 ms、下行领先上限 1 s。下表其他容量为起始设计值，需用注入拥塞和长稳数据校准。记录队列高水位、最老项年龄、丢弃样本数、缺口范围和原因。

| 位置 | 容量或预算 | 满载策略 |
|---|---|---|
| 唤醒本地环与一次性前置段 | 保存最近 2 s，最多 100 帧，含头 65600 B | 覆盖最老样本。边界已丢则按截断处理。前置与实时队列分开限额，前置未送完时实时音频继续采集，若积压破坏连续性则本句重说 |
| 端侧实时上行待发 | 5 帧，100 ms | 达限淘汰最老未发送媒体，合并缺口报告。持续拥塞不追赶补发，按断线恢复。闭麦或挂断直接清空 |
| VFS 识别前导 | 默认 12 帧，240 ms，独立于实时待发队列 | 环形覆盖，识别时按采样位置去重，不跨代次、缺口或闭麦边界 |
| VFS 实时接收至 ASR | 10 帧，200 ms | 过期先丢，缺失标记传入判停逻辑。首次前置另按 100 帧一次处理，追不平且实时队列溢出时提示重说 |
| VFS 下行待写与已发未播 | 待写 5 帧，100 ms。已发未播正常推送不超过 50 帧，1 s | 队列满先暂停拉取合成结果，未能暂停时取消旧生成并截断。不得跳过中间语音继续播尾段。周期 ACK 停止增长时停止预推 |
| 端侧播放 | 起播 3 帧，最多容纳 50 帧未播，包含在上述已发未播中。另留至多 300 ms 回退历史 | 暂停保留有效缓冲，不足时不虚构已播。回退仅重读历史，重新追到原位置前冻结新增预推。超出容量中止本回答并回报最后位置 |
| 控制待发与恢复日志 | 每方向待发 64 条或 64 KiB。每会话的可重放状态与命令去重记录各 512 条、512 KiB、60 s，任一先到即达限 | 先合并观测，终态优先于尚未发送的媒体。关键控制排不下时保留本地挂断、闭麦与最终位置，转入重连对账。日志按最老先淘汰，状态序号缺口用快照，命令去重按 §3.1 |

浏览器另观测 [WebSocket.bufferedAmount](https://developer.mozilla.org/en-US/docs/Web/API/WebSocket/bufferedAmount)。

常规上行在待写字节达 5 帧等价量时暂停新媒体写入，降至 2 帧以下恢复。前置段仅本次可额外占用其独立预算。

已送进浏览器队列的数据无法由应用撤回，若最老实时帧持续超过 200 ms，关闭旧连接并按 §4.4 恢复。不要把传输层排空计为对端播放。

### 6.2 定版反例

| 输入 | 唯一预期 |
|---|---|
| 上行 65535→0，缺失一帧又迟到，随后半句停流 3 s | 回绕不判为丢帧，已补过的位置不重送。无论补入多少静音均不提交 |
| 代 4 已播 1200 ms，未取消时回退至 1000 ms，旧进度重复到达 | 新 ACK 可回退当前游标，已播边界仍为 1200 ms。重播至 1200 ms 前不增长。终态后旧 ACK、旧 clear 均不能影响代 5 |
| 最后已应用 812，813 为过期回复或已淘汰 | 前者按序跳过播放，后者取快照。两者恢复后播放器均空闲，无未播历史、无工具重发 |
| 断网 29 s 再鉴权 4 s，与断网 32 s 再鉴权 1 s | 同在第 33 秒收到请求，前者可续接，后者超窗。另测 12、30、31、60 s，闭麦 15 s 和断网中挂断 |
| 暂停、闭麦、控制拥塞时点击挂断 | 本地立即停上行和停播，目标 ≤300 ms。重连仅补结束通知，不重拨，不撤销已受理任务 |
| 只听中升级为通话，随后断线经快照恢复，有旧任务回执 | 保持 `listen_only`，静默保存回执。解除只听后不补执行，挂断再拨默认 `normal` |

## 7. 北向映射

模型适配器属于会话服务，按[模型契约](../deploy/model.md)调用独立模型服务。级联按下表映射，缺失事件不伪造。

| 内部语义 | 级联 | VFS 约束 |
| --- | --- | --- |
| 建会 | 解析识别、生成和合成路由 | 核对会话能力、格式、端点与授权 |
| 上行 | 交给 ASR，按协商能力返回段末结果或快照 | 按协商节拍输入，仅有段末结果时不模拟增量 |
| 轮次 | 流式识别与句末校对只产生候选。提前准备的草稿须经终稿复核 | VFS 独占提交。核实终稿与策略后才可请求正式答复 |
| 打断 | 前台停播，会话服务取消对应回复并隔离迟到帧 | 区分本地停播、上游取消和上游历史截断 |
| 闭麦 | 停止上传真实采音 | 不再发送麦克风样本。按支持的方式静音或结束输入 |
| 模型信号 | 转写、文本与音频按轮归属 | 模型信号仅供会话服务判断。工具提案须另行授权 |
| 续接 | 按 §4.4 协商续接，未协商则新建会话 | 模型句柄不能证明业务状态已恢复 |
| 关闭 | 清理本轮输入和输出 | 根据能力关闭上游，不能因此撤销已受理任务 |

选路需同时满足配置、策略与实际能力。用户界面保持一致是设计目标。切换应在安全边界进行，不能假定当前回复可以无损移交。

## 8. xiaozhi 兼容映射（可选适配）

| xiaozhi（设备 ↔ 服务端） | 方向 | VFS 内部事件 | 备注 |
|---|---|---|---|
| WS 请求头 `Authorization`、`Protocol-Version`、`Device-Id`、`Client-Id` | 设备 → | 鉴权、设备档案 | |
| `hello`（`audio_params`：opus、16 kHz、60 ms） | 设备 → | `session.update`（声学档 `esp32-small`） | 服务端回 `hello`（`transport: websocket`，下行 24 kHz） |
| 二进制 Opus（v1 裸包 / v2 16 B 头含 ms 时间戳 / v3 4 B 头） | 双向 | 上行 / 下行音频帧 | v2 时间戳可用于延迟分解 |
| `listen` `state:start`，`mode:auto/manual/realtime` | 设备 → | 开始上行。`realtime` 对应持续上行（需硬件 AEC） | `auto` 为半双工 |
| `listen` `state:stop` | 设备 → | `input_audio_buffer.commit`（PTT） | |
| `listen` `state:detect` + 唤醒词文本 | 设备 → | 唤醒事件 | |
| `abort` `reason:wake_word_detected` | 设备 → | `barge_in.local stage=stop` + `response.cancel` | 须先确认近端用户呼唤意图，仅命中词不取消 |
| `stt` | → 设备 | `…input_audio_transcription.completed` | |
| `tts` `state:start/stop/sentence_start` | → 设备 | `response.created` / `response.done` / 字幕分句 | |
| `llm` `emotion` | → 设备 | 表情（可选扩展） | |
| `mcp`（JSON-RPC 2.0） | 双向 | 工具调用通道 | 只接统一工具注册表，声明实际取消与补偿能力 |

xiaozhi 没有播放进度回执，`tts stop` 是服务端发给设备的指令，不能证明设备已播完：下发量减去设备队列估计只供诊断。无可证实的播放前缀时，不把未确认文本写入对话记忆。

<a id="9-换连接后的旧音频与任务回执后续验收例"></a>

## 9. 换连接后的旧音频与任务回执

E1、E2 指旧、新连接实例，独立于下行播放代次 `epoch`。以下沿用 [工具与任务](../architecture/actions.md) 的任务契约。

领域字段 `taskId / operationId / receiptId` 在 VFS 线上写作 `task_id / operation_id / receipt_id`。

| 顺序 | 输入 | 预期 |
|---|---|---|
| 1 | E1 播放回复 R4，`epoch=4`。经批准且允许跨通话执行的任务 T7、操作 O2 已受理，随后 E1 断开 | 封住 R4，按已播前缀截断。T7 仍按原授权执行 |
| 2 | E2 建立后，R4 的旧 TTS 和 O2 的成功回执各迟到两次 | 两份旧音频都丢弃，不进入播放或记忆。任务服务核验主体、来源和版本，在 `(taskId, operationId)=(T7,O2)` 下按步骤、版本和回执 ID 去重。相同终态只持久化一次，任务版本只推进一次，不唤起旧轮播报 |
| 3 | 用户在 E2 新一轮询问 T7 进度 | 核验归属后只读账本。回执未到时答当前已知状态，到达后按可核验证据回答。禁止重发创建或派发，禁止重播 R4 |

- **创建 ACK 遗失。** 先用原 `idempotencyKey`（线上 `idempotency_key`）查账本及可用的外部记录。无法查询且无可靠去重保证时，标记 `result-unknown`，保持待核并转人工，不据超时重建任务。
- **取消。** 取消请求已受理仅为 `cancel_requested`。确认未执行、已停或剩余步骤作废后才能标 `canceled`，保留已完成部分。取消未赶上时如实记录成功。
- **报告回执。** 报告任务检索已授权资料并生成可再次打开的报告。仅在验证获授权用户可重新打开已保存的报告后确认成功，回执关联原任务、操作、报告引用与版本。新会话复核权限后重读同一版本，撤权后拒绝读取。报告完成、通知送达和用户打开分别取证。这些业务状态独立于媒体协议字段。
- **挂断后完成。** 另测 E1 已挂断的情形。终态和待发通知（outbox）同事务持久化，重复终态不得重复建通知。默认通过仍有授权的渠道主动通知，无需用户另行要求。
  - 关闭页面并断开媒体连接后仍须实际收到通知。系统推送可附受控报告入口，按接收端授权核对渠道和送达证据。无渠道或不可达须能追踪。送达不明不算送达，重试通知不重做工具，禁止唤醒 E1。
- **跨会话恢复。** 新呼叫独立鉴权，核验主体、归属与权限后分别查询任务结果及通知状态。恢复未完成步骤须复核剩余授权，不能依赖媒体续接令牌、已过期窗口或设备标识。
  - 长期记忆开启且已授权时自动提炼有来源的已确认偏好与决定，按[记忆规则](../architecture/memory.md)核对排除、更正与删除。
- **MCP。** 常规 MCP 工具与自定义工具共用注册、授权与执行约束。
  - 仅在双方完成能力协商、目标工具支持时选用 [MCP Tasks](https://modelcontextprotocol.io/specification/2025-11-25/basic/utilities/tasks)。
  - 协议 ACK、任务句柄和进度通知均不能替代本地持久结果及业务完成证据。

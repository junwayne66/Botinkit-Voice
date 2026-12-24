# Botinkit-Voice · 前台服务 SDK

**每次通话只有一个采播宿主。** 前台负责音频、设备权限、本地队列与通话控制。

各端[共享状态、交互规范和测试用例](../docs/architecture/frontend.md)，独立渲染。核心 SDK 不依赖 UI。

下表列出现有实现。[桌面 H5](../web/app/README.md) 使用浏览器采播。

可选桌面包装、原生参考应用和板端交互的代码位置见[开发总纲](../docs/develop/README.md#32-目录与合并责任)。

| 前台实现 | 集成方式 | 采播边界 |
| --- | --- | --- |
| [Go](go/README.md) | macOS 等宿主可嵌入 Go 模块，或通过命令行接入 | 支持 PCM 管道、文件和宿主音频接口。H5 的同源代理不占用音频设备 |
| [Android](android/README.md) | Kotlin AAR 集成到宿主，用户触发麦克风前台服务 | 使用 AudioRecord 和 AudioTrack 管理设备采播、焦点和路由 |
| [嵌入式 C++](esp32/README.md) | 以 ESP32 为例，接入 ESP-IDF 组件或替换音频适配 | 通过板级驱动进行 I²S 采播 |

任务执行期间，前台维持采播与控制。打断播报不取消任务，重呼不重发任务。采播核心不负责业务持久化，也不持有工具或模型凭据。

**[客户端与模块选择](../docs/develop/README.md#placement)。** ESP32 与 Android 可各自单独连接同一套 [VFS](../services/vfs/README.md)，并存时互不转发。

以下是设计边界，现状见[运行能力与限制](../docs/deploy/vfs.md#6-运行能力与限制)。

- **ESP32** 只采播，全部业务模块由服务端提供。
- **Android** 可全部使用服务端模块，或用本机模块替换自己使用的部分，例如记忆处理和存储。不改变其他客户端。

各平台按[同一份 04 规范](../docs/architecture/frontend.md#design-source)交付采播核心和可选参考 UI。

构建核心无需显示依赖。各端现有示例和拟增包装见[目录图](../docs/develop/modules.svg)。

[模型服务](../docs/deploy/model.md)独立管理本地及云端的 ASR → LLM → TTS 级联模型。前台只按协商能力接入。

按配置、策略和能力选择适配路线是[架构设计目标](../docs/architecture/README.md)，不承诺任意模型兼容或回复中无损切换。

## 联调契约

当前适配采用 `vfs.v1`，媒体用二进制帧，控制用 JSON。握手后核对 `session.created.capabilities`。

当前通话只使用已协商的子集，不假定支持唤醒、语义打断或断线续接。失联后清除旧队列，显式重开，不补发录音。旧连接能否续接与新会话能否按授权读取既有任务是两个独立问题。

详见[协议](../docs/protocol/README.md)。

- [样本说明](protocol/README.md)、[生成器](protocol/generate.py) 和 [上行](protocol/uplink.bin)、[下行](protocol/downlink.bin)、[短尾](protocol/tail.bin) 供各语言读取。
  - 16 字节小端头依次为方向、codec、flags、保留字节、epoch/seq 两个 uint16、采样位置和采集时刻两个 uint32。
  - PCM16LE，单声道 20 ms。16 kHz 上行 656 字节，24 kHz 下行 976 字节，尾帧按实际采样数推进。
- 客户端先发 conversation.start，获准后按 input_audio.started 指定的上行代次送音。闭麦清空未提交片段，再开麦增加代次。下行代次由 VFS 分配。用户打断先本地停播，再按 response_id、epoch 取消，旧代 clear 不能影响下一轮。
- [设备控制 Schema](protocol/control.schema.json) 覆盖当前客户端事件子集。[控制重放](protocol/controls.json) 含重复闭麦、开麦换代、心跳、旧回复取消与迟到回执，在后端实装测试中复用。不同实现共用黄金帧，各自测试状态机。
- 可靠事件按 c-N 幂等，服务端只缓存最近 64 条，冲突或过期拒绝。回执用内容项和 ack_seq 区分。仅完整播放、有有效最终回执时存至多 6 对临时对话。Go 文件和普通管道没有设备游标，不把文件写入算成已播。

[前台服务部署](../docs/deploy/README.md) · [验收索引](../docs/validation/README.md)

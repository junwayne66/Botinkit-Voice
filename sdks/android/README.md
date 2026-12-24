# Botinkit-Voice · Android 前台服务

这一前台服务实现由宿主通过 Kotlin AAR 集成，最低 Android 12（API 31），编译 API 35。

只实现 [三层部署](../../docs/architecture/README.md) 的通话端和 [协议](../../docs/protocol/vfs-v1.md) 的 call 子集。

运行时仅连接配置的 VFS。此包不包含模型配置、模型凭据、唤醒、任务执行器或自动另开通话。

[前台设计](../../docs/architecture/frontend.md)默认采用独立原生参考应用。交付物分为通话 AAR 和可选的[模拟器参考 APK](#模拟器参考应用)。界面不进入 AAR。WebView 展示可选，不能与原生音频服务同时采播。

Android 可以单独接入 VFS。[本机模块可选方案](../../docs/deploy/android.md)只影响本客户端。当前采播 AAR 不含本机记忆模块。

[离线构建](#离线构建与接入) · [宿主发起](#由宿主显式发起) · [适配边界](#适配边界)

## 离线构建与接入

完成下列工具链和依赖准备后，在 `sdks/android` 执行 `python3 -B build.py`。

脚本用本地 Kotlin 2.1.20 编译 Android 类和 JUnit 4.13.2 测试，以同一份 classes.jar 跑协议测试。

aapt2 校验清单，D8 对 SDK 连同应用依赖做 API 31 转换检查，最后生成 `build/repo/dev/vfs/vfs-android/0.1.0/vfs-android-0.1.0.aar` 与同目录 POM。只在本目录下生成文件，无下载和发布步骤。

- 用 `JAVA_HOME` 指定 Java 21 运行时根目录，用 `ANDROID_HOME` 指定 Android SDK 根目录。需要 API 35 的 android.jar、Build Tools 35.0.0 的 aapt2 和 37.0.0 的 D8。
- 从 `GRADLE_USER_HOME` 或默认 Gradle 缓存取脚本列明的依赖。应用需解析 Kotlin 标准库 2.1.20、OkHttp 4.12.0 及其 Okio 3.6.0、Gson 2.11.0。AAR 仅含本 SDK 的类和 Manifest。
- 将 `build/repo` 作为宿主本地 Maven 仓库，保留应用已有的依赖仓库。以下两行分别放在仓库块与应用依赖块中。路径按宿主位置调整。

```kotlin
maven { url = uri("path/to/sdks/android/build/repo") }
implementation("dev.vfs:vfs-android:0.1.0")
```

## 由宿主显式发起

只在已展示的通话界面、用户点击通话时启动。宿主先通过 Android 权限界面申请 `RECORD_AUDIO`，用户拒绝时保持未开麦。

Android 13 及以上另按系统要求处理通知授权。未获通知展示权限时，宿主仍须提供明确的闭麦、开麦和挂断按钮，接话停播不依赖按键。服务声明由 AAR 清单合并到同一进程。不要把令牌放入资源文件、URL、Intent 或日志。

```kotlin
import dev.vfs.android.VoiceCalls
import dev.vfs.android.VoiceConfig

// 参数由受信任的宿主在运行时提供。此函数直接接在前台通话按钮上。
fun call(activity: android.app.Activity, url: String, id: String, token: String,
         trustedLeaf: ByteArray?) {
    if (activity.checkSelfPermission(android.Manifest.permission.RECORD_AUDIO)
            != android.content.pm.PackageManager.PERMISSION_GRANTED) {
        activity.requestPermissions(arrayOf(android.Manifest.permission.RECORD_AUDIO), 47)
        return // 用户授予权限后回到可见界面再点通话
    }
    VoiceCalls.start(activity, VoiceConfig(url, id, token, trustedLeaf))
}
```

可把应用级状态接收器作为 `VoiceCalls.start` 最后一个参数。回调在主线程，避免捕获 Activity。服务持有音频资源，UI 重建后可继续调用下列接口。进程退出后由用户在前台重新发起。

| 接口 | 行为 |
|---|---|
| `VoiceCalls.setMuted(true)` | 关闭本地上行，释放录音器与 AEC，保留下行和心跳 |
| `VoiceCalls.setMuted(false)` | 在现有通话内重建录音器，换上行 epoch，序号与采样位置从零开始 |
| `VoiceCalls.interrupt()` | 立即清当前下行并针对旧回复发送取消。上行继续，不撤销业务动作 |
| `VoiceCalls.hangup()` | 关闭录放、释放焦点与通信路由，结束前台服务。联网时尽力发出对话结束 |

## 适配边界

- 地址仅接受 `wss://主机[:端口]/vfs`，通过 `Device-Id` 和短期 Bearer 令牌认证，要求选中 `vfs.v1`。公信链可不传证书。
  - 自签部署须经独立可信渠道提供 DER 或 PEM 叶证书，只使用该锚和证书公钥固定值，并保留默认域名校验。用 IP 连接时证书 SAN 必须含对应 IP。更换证书后更新宿主供应的证书。
- 选用内置单麦与外放路径。用户应明确知道要使用外放。当前为外接通信设备时不自动切换。输入 16 kHz，输出 24 kHz，单声道 PCM16，20 ms。
  - 系统按设备实际采样率做硬件适配。SDK 仅显式申请系统 AEC，读取可用性及启用状态。平台内部是否已有处理、实际抑制效果与 NS 状态仍需分开核对。
  - 不可用时默认停止。仅在明确的实验场景可由宿主选择 `allowWithoutAec = true`，此时报告降级。仅在隔离合成回放或宿主能限制为按键轮流说话时试用，否则拒绝，不能据此宣称支持双讲。
  - 蓝牙与切路续播未开放，实际路由不符、权限失效、焦点丢失或录音被系统静音时结束本次通话。
- 上行待发积压到 5 帧即停，待处理回调上限 64 条。下行连续三帧起播，短尾提前排程。待播不超过 1 秒。迟到的旧回复和重复帧丢弃，序号断洞或容量超限时关闭当前连接，避免把补静音当作用户说完。
  - 播放进度用 AudioTrack 播放头，首声仅在可用时读取输出时间戳，误差未校准。不能以这些值证明扬声器实听效果。
- 同一条回复的 `playback.ack` 与 `playback.stopped` 共用递增的 `ack_seq`，均带 `response_id`、`item_id`、`epoch`、`position_ms` 和 `played_ms`。
  - 当前播放器无回退功能，两种位置取同一条连续播出的时间线。停播后不再上报旧代进度。
- 仅在服务端协商续接且宿主配置 `recoveryTicket` 时，活动通话遇到 WebSocket 异常会尝试一次认证恢复。回调在工作线程获取同设备同通话的新短票，须自行限制耗时。旧连接的回包和积压音频丢弃。服务端裁决 30 秒恢复窗口，双方核对状态快照与 `session.ready` 后才重建上行，保留闭麦和只听。失败由用户重新接听。每 5 秒发送心跳，连续两次未收到匹配回执时关闭。长期网络切换和实际闭麦延迟仍需实测。
- 采集从上次成功轮询起计时，首帧从启动采集起算。读前或读完已达 100 ms、帧龄超过 100 ms，丢弃过期输入并发 `input_audio.gap`（旧代次、首个缺失样点、时长未知、`capture_stall`）。间断不计入静音。
  - 首次重建录音器并增加输入代次。`VoiceUpdate("gap")` 用 `reason` 区分读前超时、读后超时、帧龄过大，恢复成功时携带新代次。5 秒内再次超时仍报告缺口，保留故障代次，随后以 `AUDIO_FAILURE` 结束，不再重启。关闭前排队发送不保证送达。此保护与语义追问独立。
- `VoiceCalls.start(activity, config, onUpdate, onState)` 在主线程交付[事件](src/main/kotlin/dev/vfs/android/VoiceUpdate.kt)。`caption` 按轮次和修订替换，`final` 标记终稿。`answer` 是累计文本，`board` 只显示显式下发的内容，示例按纯文本展示。`policy` 表示会话策略，`playing` 与 `stop` 反映数字播放，音量事件的 `level` 携带 0–100 的相对峰值，仅用于界面。附和不降音，收到匹配回复的停播指令时清旧队列并持续采集。
- JVM 测试读取 [三份黄金帧](../protocol/)，覆盖帧头、短尾、时标回绕、收发代次、打断、旧回复、队列上限、重复控制、心跳和认证入口。音频端口为替身。构建与 DEX 检查不能验证 Android 系统生命周期、真实录放、AEC 效果或权限弹窗。

## 模拟器参考应用

在 Mac 用隔离的 API 34 Android Emulator 验证 [Kotlin 界面](src/demo/kotlin/dev/vfs/demo/CallActivity.kt)、麦克风前台服务、WSS 与 Go VFS。本机测试用 `-gpu host -no-audio`，保持宿主音频关闭。应用仍需虚拟录音权限，点击接听才申请。两种模式共用前台服务、协议和 AudioTrack 数字播放头，均不证明实机出声、外放双讲或 AEC。

| 采集时钟 | 选择方式 | 上行路径 |
|---|---|---|
| 原生时钟 | 以下命令显式传 `--native-clock` | 每 320 样点由虚拟 AudioRecord 实际读出。保留原包头与采集节奏，发送前以合成音或零覆盖全部净荷 |
| 回放时钟 | 省略该参数 | 演示端按 20 ms 节拍打包，不启动 AudioRecord。仅用于界面和协议预览 |

软件渲染下观察到调度长停顿和虚拟采集供帧不足。更换图形后端后需复测，禁止通过延长采集时限或补静音通过验收。

以下命令从项目根目录执行。准备上述离线编译环境、Go 模块缓存、Tingting 声线、ffmpeg 和 adb。仅对专用的新模拟器执行安装，勿覆盖现有应用。例中 `emulator-5650` 只代表本次测试实例，需匹配已启动模拟器。运行时保留终端，退出按 Ctrl+C。

```sh
export ANDROID_SERIAL=emulator-5650
python3 -B sdks/android/build.py
python3 -B sdks/android/demo.py
out="$PWD/sdks/android/build"
(cd services/vfs && GOWORK=off GOPROXY=off go test -c -mod=readonly -o "$out/test-vfs" ./cmd/vfs)
adb -s "$ANDROID_SERIAL" install --no-incremental "$out/Botinkit-Voice-demo.apk"
python3 -B sdks/android/emulator.py "$out/test-vfs" --native-clock
```

[构建脚本](demo.py)只在 build 下生成调试包及本地签名材料。[测试接线](emulator.py)通过 adb reverse 使用虚拟机回环端口 19445、19446，分别提供 WSS 与一次性票据获取。复用[隔离 Go 测试入口](../../services/vfs/cmd/vfs/esp32_sim_test.go)，不启动 ESP32 客户端。正式 AAR 不依赖 adb、本机代理或测试模型。默认演示无外部推理，原生时钟在虚拟机卡顿时会如实报告缺口，丢弃残句，需挂断重播。真实级联专项走原生时钟，只使用获准的合成样本对，模型凭据留在主机。

在模拟器应用列表点 **Botinkit Voice**，再点绿色电话。接听后自动播放下列六段合成输入。默认识别与回答使用固定顺序的替身，停顿、触发、话权与恢复由 Go VFS 处理。

按[主屏文案原则](../../docs/product/features.md#7-主屏文案)，待机和挂断后只显示图标、光球和接听按钮。通话中通过宿主终端的 `AVD ready native`、`offline` 或 `live` 核对原生时钟、回放时钟或真实级联。步骤序号见 `VoiceDemo` 日志的 `sample` 字段。若显示“采集中断”，挂断后重新接听。

| 输入 | 应看到的结果 |
|---|---|
| 我想去 → 稍候 → 北京，怎么走 | 未完时保持草稿，只追问一次。续说合并，北经替换为北京 |
| 嗯 → 为什么 | 附和不降音，实质接话停止旧回复，随后正常播完新的回答 |
| 先听我说 → 模拟掉线 → 今天下午我准备去公园 | 恢复后保留只听，字幕有终稿，不新增回复 |
| “今天下午我准备去公园”定稿后闭麦、开麦、挂断 | 通话计时不中断，挂断回到待机。中途闭麦会使该轮作废，挂断再接可从头演示 |

[宿主接入手册](../../docs/deploy/android.md) · [验收索引](../../docs/validation/README.md)

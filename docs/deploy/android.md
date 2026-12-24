# Android · 集成通话前台服务

[架构](../architecture/README.md) · [VFS 部署与设备准入](vfs.md) · [协议](../protocol/vfs-v1.md) · [前台设计](../architecture/frontend.md)

[sdks/android](../../sdks/android/) 提供 Kotlin AAR，集成到已有宿主应用。最低 API 31，编译 API 35。现有产物不含独立 APK。

| 接入方式 | 谁持有音频 | 界面职责 |
| --- | --- | --- |
| 原生宿主 | 麦克风前台服务用 AudioRecord、AudioTrack 和 WSS 客户端采播与通信 | 默认设计用可选原生参考应用。核心 AAR 不含界面 |
| 原生宿主配 WebView | 仍由原生服务持有 | 只传按钮与合并后的展示状态，不开放音轨、播放时钟或逐帧回执 |
| 独立 Android 浏览器 | 浏览器独占采播 | 按 [Web 路径](web.md)另验，不同时启动原生采播 |

**独立接入。** Android 宿主直接连接 VFS，无需其他客户端。[模块选择设计](../develop/memory.md#android-memory)允许 Android 使用全套服务端模块，或只为本机选择本地记忆等模块。

此选择不改变其他客户端，不触发共享或同步。以下构建命令只针对现有采播 AAR，不包含本机记忆实现。

[构建 AAR](#1-构建-aar) · [宿主接入](#2-接入宿主) · [生命周期](#3-生命周期与联调)

## 1. 构建 AAR

准备 Python 3 和以下离线环境。命令从项目根目录运行，无需手机、令牌或 VFS 服务。

| 输入 | 要求 |
|---|---|
| `JAVA_HOME` | 指向含 `bin/java` 的 Java 运行环境，未设置时用 PATH 中的 `java`，参考构建使用 Java 21 |
| `ANDROID_HOME` | 也可设置 `ANDROID_SDK_ROOT`。Android SDK 需包含 `platforms/android-35/android.jar`、Build Tools 35.0.0 的 aapt2 和 37.0.0 的 D8 |
| `GRADLE_USER_HOME` | 默认 `~/.gradle`。其 `caches/modules-2/files-2.1` 需已缓存 [build.py](../../sdks/android/build.py) 中全部 jar，包括 Kotlin 编译器及标准库 2.1.20、OkHttp 4.12.0、Okio 3.6.0、Gson 2.11.0、JUnit 4.13.2 |
| 测试输入 | [sdks/protocol](../../sdks/protocol/) 下的上行、下行与短尾黄金帧 |

```sh
cd sdks/android
python3 -B build.py
```

成功时 JUnit 通过，aapt2 完成清单检查，D8 完成 API 31 转换检查，最后打印 AAR 相对路径和 SHA-256。

产物位于 `build/repo/dev/vfs/vfs-android/0.1.0/`，含 `vfs-android-0.1.0.aar` 与同版本 POM。

脚本不联网拉包，遇到 `Missing cached jar` 时按具体名称和版本补齐构建环境。

## 2. 接入宿主

在宿主的依赖解析仓库中加入 `sdks/android/build/repo`，按实际位置修改下面的本地路径。保留原有依赖仓库。

AAR 只封装 SDK 自身类和清单，运行时依赖通过 [POM](../../sdks/android/pom.xml) 解析。

```kotlin
// settings.gradle.kts 的 dependencyResolutionManagement.repositories 内
maven { url = uri("/absolute/path/to/sdks/android/build/repo") }

// 宿主 app/build.gradle.kts 的 dependencies 内
implementation("dev.vfs:vfs-android:0.1.0")
```

检查合并后的 [AndroidManifest](../../sdks/android/src/main/AndroidManifest.xml)。

`dev.vfs.android.VoiceService` 应与宿主同进程，`exported=false`，前台服务类型为 `microphone`。

声明包含网络、录音、修改音频设置、前台服务、麦克风前台服务和通知权限。由宿主按系统版本处理通知授权，通知不可见时保留挂断等控制。

由受信宿主在运行时取得 [VoiceConfig](../../sdks/android/src/main/kotlin/dev/vfs/android/VoiceConfig.kt) 的参数。确保设备可通过获准的服务地址接入 VFS。

| 参数 | 值和边界 |
|---|---|
| `url` | `wss://<主机>:<端口>/vfs`，不接受用户信息、查询或片段 |
| `deviceId` 和 `token` | 已登记的设备标识及与之绑定的单次短票。通过 `Device-Id` 和 Bearer 请求头发送，子协议为 `vfs.v1` |
| `certificate` | 使用系统信任链时传 `null`。自签 VFS 由独立可信渠道提供当前 DER 或 PEM 格式的公开叶证书。SDK 限定信任锚并固定公钥，保留 SAN 校验。以 IP 连接时证书须包含该 IP |
| `allowWithoutAec` | 默认 `false`。缺少可用系统 AEC 时停止。仅经明确允许的降级实验才可设为 `true`，宿主须限制为按键轮流说话或拒绝通话。开关本身不会提供这个保护，不能据此启用外放全双工 |

不要把票据写入资源、Intent、URL、磁盘日志或仓库。证书轮换后重新分发可信叶证书，重拨使用新票。无需模型密钥。

## 3. 生命周期与联调

只在有焦点的可见 Activity 中响应用户主动操作。先申请 `RECORD_AUDIO`，被拒绝时不开麦。若刚完成授权，等前台窗口恢复焦点，再由用户点击通话。

示例供宿主已有按钮调用，`report` 在主线程接收状态，建议使用应用级状态接收器。

```kotlin
import android.Manifest
import android.app.Activity
import android.content.pm.PackageManager
import dev.vfs.android.VoiceCalls
import dev.vfs.android.VoiceConfig
import dev.vfs.android.VoiceState

fun startCall(activity: Activity, config: VoiceConfig, report: (VoiceState) -> Unit) {
    if (activity.checkSelfPermission(Manifest.permission.RECORD_AUDIO)
        != PackageManager.PERMISSION_GRANTED) {
        activity.requestPermissions(arrayOf(Manifest.permission.RECORD_AUDIO), 47)
        return
    }
    VoiceCalls.start(activity, config, report)
}
```

同一进程只允许一通。服务持有音频资源，界面重建时无需重启。进程退出后不自动重拨或恢复采音。现有实现选择内置麦克风与外放，启动前让用户知晓。蓝牙、外接路由和切路续播均未开放。

| 操作或状态 | 检查点 |
|---|---|
| `CONNECTING` → `LISTENING` | 核实就绪、通知和音轨。用一条获准的短语核验真实回包。状态回调单独不能证明麦克风有信号 |
| `VoiceCalls.setMuted(true)` | 停上行、释放录音器及 AEC，保留下行和心跳，收到 `MUTED` |
| `VoiceCalls.setMuted(false)` | 重建录音器并换上行代次。录音 16 kHz，播放 24 kHz，单声道 PCM16，每帧 20 ms |
| `VoiceCalls.interrupt()` | 本地清当前回答，发出对应回复的取消，后续上行继续 |
| `VoiceCalls.hangup()` | 结束采播，归还焦点和通信路由，移除前台通知，结束后可重新发起 |
| `AUDIO_FAILURE` | 核对录音权限、焦点、系统静麦、实际输入输出路由和系统 AEC。降级实验的 `AEC_UNAVAILABLE` 可紧接 `LISTENING`，需单独记下 |
| `CONNECTION_FAILURE` | 核对资格、票据和证书，检查握手、心跳与连接积压。建连预算约 15 秒，上行待写达到 5 帧或心跳连续两次缺回执会失败 |

[VoiceService](../../sdks/android/src/main/kotlin/dev/vfs/android/VoiceService.kt) 和 [AndroidAudio](../../sdks/android/src/main/kotlin/dev/vfs/android/AndroidAudio.kt) 的播放进度取自 AudioTrack，不能代替实际扬声器测量。宿主安装与设备联调需另行核对权限、通知、前后台切换和音频路由。上表是获准装机后的检查步骤。具体环境和验证范围见[验收索引](../validation/README.md)。

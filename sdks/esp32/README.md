# Botinkit-Voice · 嵌入式 C++ 前台服务示例

**首验目标为 [Voice86 B5.7P](../../docs/deploy/esp32.md#headless)。** 模组为 ESP32-S3-WROOM-1U-N8R8，8 MiB Flash、8 MiB PSRAM。无屏，SW1 为通话按键，SW2 为独立深睡拨档。仅对符合原厂启动链与空槽条件的设备使用[第二槽版](../../docs/deploy/esp32.md#从原厂-v8-安装到第二槽)。下文方屏模拟器、[ES3C28P](#es3c28p)、[旧手表](#watch16)和 `example/` 参考工程均不能证明该板兼容。

[ESP32 独立接入 VFS](../../docs/deploy/esp32.md)，仅采播，业务模块全部使用服务端实现。无需配对手机。

Voice86 按[无屏交互规范](../../docs/architecture/frontend.md#headless)使用按键和声音反馈。轻量屏仅适用于其他有屏宿主。

宿主安排同一任务调用 `poll` 和控制接口，其他线程只提交命令。显示逻辑归示例应用，不要求核心组件依赖浏览器、显示库或声学前端。外放能力按实板验收。

[Voice86](#voice86) · [Mac 方屏](#mac-方屏模拟器) · [ESP-SR AFE](#afe) · [板级接口](#参考板和接口) · [构建与验证](#构建与验证) · [宿主接入](#宿主接入) · [证据边界](#边界与证据)

<a id="voice86"></a>

## Voice86 无屏宿主

[应用入口](voice86/main/application.cpp) · [板级音频](voice86/main/audio.cpp) · [电源](voice86/main/power.cpp) · [配网](voice86/main/network.cpp) · [构建和配网步骤](../../docs/deploy/esp32.md#headless)

| 运行方式 | 短按 SW1 后松开 |
|---|---|
| 完全断网 | 播放本地提示后开放 5 秒指令窗口。只在设备识别，不建立 VFS 连接。网络恢复也不补传 |
| 联网 | 有路由和短票时直连获准的 VFS。握手与校准通过后开始通话，再按挂断。缺路由或短票时提示后进入本地窗口。若有票但建连失败，报错并清票。未补票时下次短按进入本地窗口 |

Voice86 拨号与通话期间使用 [`WIFI_PS_NONE`](https://docs.espressif.com/projects/esp-idf/en/stable/esp32s3/api-guides/wifi-driver/wifi-performance-and-power-save.html#station-sleep)，结束恢复默认省电。实时接收会增加耗电。

| 通话链路 | 约束 |
|---|---|
| 采播与会话 | 只有设备主任务操作 `Session`。采播按 I²S 节拍推进，控制优先，待发音频限 5 帧。队列溢出时发出 `input_audio.gap` 并重启输入代次，不补发积压语音 |
| [端上语音活动](voice86/main/activity.cpp) | AEC 与降噪每 20 ms 交付 320 个 16 kHz 样点。独立的低优先级任务用 VADNet 分析副本，给 MultiNet 保留 240 ms 前导。观测队列上限 24 帧，拥堵时丢弃积压并清分析状态，计入 `vskip`。不以本地 VAD 裁切普通上行或判定语义结束 |
| [播放与回声参考](voice86/main/duplex.cpp) | 中途缺页时，用首个空页的前 1 ms 平滑回到零，同一代次恢复时用 1 ms 淡入。空页不推进播放回执。实际输出送回 AEC 参考。明确停播、换代或本地提示均清除旧边缘，不串音 |
| [WSS 发送](components/vfs_voice/ws_writer.hpp) | 本板从 80 MHz 八线 PSRAM 取指。I²S 主任务优先级 8，独立 WSS 发送线程优先级 7，最多 1 包在途，TCP 发送缓冲上限 46,080 字节。写入失败即退出该连接，不重发部分写入的帧。挂断时先停本地采播，再等发送线程退出并释放连接 |

通话时按启动以来的计数增量看 `vn`（检测帧）、`vs`（语音帧）、`ve`（进入语音次数）。`vu` 是单次检测峰值耗时，单位为微秒。未开麦时不送麦克风数据。上行使用 `vfs.v1` 的连续 20 ms PCM，VFS 按采集代次保留 240 ms 前导。无屏也能流式识别，句末复核与发言许可由 VFS 裁决。

### 本地调音与电池查询

断网时短按 SW1，等提示结束再说指令。通话中先单独说“设备”，听到确认音再说指令。识别前缀前仍是正常通话，前缀可能到达 VFS。未听到确认音时，不要继续说本地指令。

| 口令 | 本地处理 |
|---|---|
| 调大音量、调小音量 | 每次增减 10 个百分点，范围 20% 至 100%。初始 80%，重启复位。校准信号电平固定，回声参考跟随实际送出的增益和限幅 |
| 查询电量 | 取板载 ADC 最近有效电压，播到 0.1 V。供电状态、负载和充电会影响读数。读数无效不报数，不能换算成精确剩余百分比 |

[本地窗口](voice86/main/local.hpp)只接收一条命令。通话中命中前缀后关闭上行，回复结束并排空 240 ms 尾音后启动新输入代次，不补发隔离段。用 `wake` 与 `hits` 增量分别核对前缀和命令。前缀在本机识别，常开唤醒未启用。仅支持这三条命令和内置提示，没有离线自由问答。

SW2 低电平优先关闭升压并深睡。Wi‑Fi 与路由跨启动保留，短票每通重新签发。[受信 USB 宿主](../../docs/deploy/esp32.md#已安装应用的配置)可在授权窗口内自动补票，设备离开签票端后不能自行续票。

**信号验证**　[主机回放](tests/voice86.sh)覆盖去抖、启动电压、无凭据、超时、重新按键、失联、NVS 替换与丢帧。用 `VOICE86_HOST_OUT` 指定新的绝对目录，可同时导出 `voice86_pcm` 和 `host_session`。前者只转换合成 24 kHz 单声道 S16LE 到 AEC 前的 16 kHz 边界。后者由 Go 测试驱动真实 C++ 会话，传输驱动与模型为测试环境，不能证明芯片无线或实体采播通过。

```sh
export VOICE86_HOST_OUT="$(mktemp -d)/tools"
sh sdks/esp32/tests/voice86.sh &&
  (cd services/vfs && VFS_TEST_ESP32_HOST="$VOICE86_HOST_OUT/host_session" go test -v -race -count=1 ./cmd/vfs -run '^TestESP32Host')
```

## Mac 方屏模拟器

浏览器打开本机回环页。**方屏像素由固件同源的 C++ `CallScreen` 绘制**，触控回送 LVGL，采播和通话状态经过 C++ `Session` 与隔离 Go VFS 的 `vfs.v1` WSS。浏览器负责显示、按键和 Web Audio 输出。界面外的控制面板只送固定样本，不申请麦克风，不用真实身份、工具或记忆。

| 操作 | 应观察到的行为 |
|---|---|
| 默认勾选自动演示，点绿色电话 | 约半分钟内依次送入六条合成输入。无声环境在接听前选「无声验收」，仍走 Chrome 音频渲染时钟 |
| “我想去”停顿，再续说“北京，怎么走？” | 流式草稿，累计 5 秒有效静默只追问一次，续说停追问，同轮把“北经”校为“北京” |
| 回答中先“嗯”，再“为什么” | 附和不停播、不降音，实质问题停旧声，接着听到新回答 |
| “先听我说”后模拟断线，重连再陈述 | 显示续接完成、仍为只听，显示新字幕且不生成答复 |
| 取消自动演示，在两条样本之间点麦克风，再开麦、挂断、重接 | 闭麦不送 PCM，重新接听从第一条开始。样本中途闭麦会舍弃未发送部分，该轮请挂断重测 |

**从项目根构建**。使用本机已有的 C++17、CMake、Ninja、LVGL 9.5、cJSON、FreeType、Go、Python 3.12（websockets 17.4）、ffmpeg、macOS Tingting 语音和 Hiragino Sans GB 字体。`COMPONENTS` 为已备组件父目录，`FREETYPE_PREFIX` 可覆盖 Apple Silicon Homebrew 的安装前缀。Go 依赖需已缓存。无需 IDF、串口或模型密钥。

```sh
set -e
export ESP_CJSON_COMPONENT="$COMPONENTS/espressif__cjson"
export ESP_LVGL_COMPONENT="$COMPONENTS/lvgl__lvgl"
out="$PWD/sdks/esp32/.build/mac"
sh sdks/esp32/tests/mac_build.sh "$out/simulator"
(cd services/vfs && GOWORK=off GOPROXY=off go test -c -mod=readonly -o "$out/esp-gw" ./cmd/vfs)
python3.12 -B sdks/esp32/tests/mac/bridge.py --host "$out/simulator" --vfs "$out/esp-gw"
```

用 Chrome 打开 `http://127.0.0.1:18984/`，一次仅开一个窗口。终端按 Ctrl+C 停止。使用 [主机宿主](tests/mac_sim.cpp)、[本机桥](tests/mac/bridge.py) 和 [临时网关](../../services/vfs/cmd/vfs/esp32_sim_test.go)。只在打开测试页时创建 C++ 进程，接听后才签发测试票。挂断后重建空闲宿主。

**证据边界**。默认使用分段顺序固定的本机 ASR 与回答替身，Tingting 合成语音。此模式检查字幕替换和事件时序，不能测识别准确率。只在单独获准联测时才用 `--pair` 校验两条固定合成样本和显式模型配置，不接受上传。播放回报按 AudioWorklet 消费的样本估计，沿用协议估算字段，不能证明板上 DMA、扬声器声压、回声消除或实机停播。240×240 是主机示例视口。

<a id="afe"></a>

## ESP-SR 声学前端

**Voice86 B5.7P 采播。** 沿用 v8 的 24 kHz 标准 I²S、双 32 位时隙与共用时钟，保留[电池保护与深睡关断](../../docs/deploy/esp32.md#headless)。

| 位置 | 候选实现与约束 |
|---|---|
| [TX 与参考 R](voice86/main/duplex.cpp) | MAX98357A 接收左右相同的播放样本。末级幅度限于 ±6000。TX 完成回调先取出刚送出的样本再填下一页，包括限幅和补零。只把这一路用作数字参考，不能证明实际声压 |
| [本地校准](voice86/main/audio.cpp) | 活动通话内先送 80 ms 零值，再用两段短探测音与左麦 M [分别去均值并计算相关](voice86/main/duplex.cpp)。在 0–239 个 24 kHz 样点内找峰。两段须同极性、延迟相差不超过 4 点，交流 RMS ≥ 16、相关绝对值 ≥ 0.35、±4 点以外的竞争峰低于主峰的 90%。校准音和此时的麦克风数据不上传 |
| 重新测量 | 只有峰值强度、极性和延迟均合格，唯独竞争峰过近时，才在原 900 ms 时限内换码再测一次。新两段必须各自完整合格，与前两段的极性和延迟也须一致。仍不明确、超时或失步则关闭本次采播，不复用上次通话的延迟 |
| [MR 与 ESP-SR](components/vfs_afe/esp_sr.cpp) | 按已测时差延迟 R，每两页同步转换 M/R，按 10 ms 送入 16 kHz 处理链。独立任务运行 ESP-SR 2.4.7 低资源通话 AEC 与 10 ms 降噪。就绪短音也走同一 TX 参考，采集持续，不按 VAD 裁剪 |
| [近讲补偿](voice86/main/duplex.cpp) | 仅对 B5.7P 消回声、降噪后的上行做补偿。PCM16 幅度不超过 4096 时放大 4 倍，更强的声音逐步压缩至满量程内。每 20 ms 发一帧，不调整扬声器、播放参考或 VFS 的判话门限 |
| 停旧声与报告 | 清空软件待播，保持收音。已交给 DMA 的两页各 5 ms，仍计入 R。完成估计还留两页软件排队余量。附和不降音。实际尾声、长稳漂移、首字和双讲按[实板验收](../../docs/validation/acceptance.md#esp32-headless)测量 |

[通用 SDK](../../docs/deploy/esp32.md#sdk) 提供基础库和可选的 `libvfs_afe.a`。符合条件的目标可用已修正 10 ms 降噪步长的 `dist/esp32/sdk/.build-afe/sdk-ns10-6adc3aec/`，或从本版源码重建。原顶层封存包仍按旧步长调用，不能用于该 AFE 实现。

单独编入库不会打开麦克风。无屏、带屏都由同一端侧宿主控制，VFS 继续负责语义断句、有效接话与回答策略。

| 接线顺序 | 约束 |
|---|---|
| 播放 → 实际回采 R | 下行保持 24 kHz PCM16 单声道。板级取实际输出的同步回采，或用经标定的末级渲染参考。网络包、待播队列和估算 ACK 都不能代替 R |
| 近端 M + R → [Port](components/vfs_afe/include/afe_audio.hpp) | 先核实声道、增益、固定延迟与漂移。两路同钟连续变换为 16 kHz。有 24 kHz 同步原始流时可为两路分别维护 `vfs::Converter`，校正相同滤波时延。每次至多 160 对，两个索引都用 `esp_timer` 同一时间轴上的 **16 kHz 样点** |
| [Pipeline](components/vfs_afe/include/afe_pipeline.hpp) → [EspSr](components/vfs_afe/esp_sr.cpp) | 交织 MR，使用乐鑫 [AFE AEC](https://github.com/espressif/esp-sr/blob/2f8c4b0459db5bbb39abd77adae27962d6d94bcb/include/esp32s3/esp_afe_aec.h) 的 VC、低成本、滤长 4。查询实际块长，按字节检查回量，跨块保留余样。每 320 点拆成两段，各用同一实例的 [NS](https://github.com/espressif/esp-sr/blob/2f8c4b0459db5bbb39abd77adae27962d6d94bcb/include/esp32s3/esp_ns.h) 按顺序处理 160 点（10 ms），上行仍为 20 ms |
| 处理结果 → `Session::capture` | 只送处理后的 16 kHz 单声道，每帧净荷 640 B，含头 656 B。保留首样采集时标，静音样点也连续发送。通用 AFE 不做 VAD 裁剪，不依赖唤醒词或命令模型。Voice86 的 VADNet 与 MultiNet 在分析副本上运行，模型内嵌应用，无需额外模型分区 |

**宿主分工**。板方实现 `vfs::afe::Port`。RX 初始关闭。获准的活动通话允许短时本地校准，通过后由 `capture(true)` 启用处理输入。失去参考或换线时撤销验证，停止旧采集，重新标定后再启用。不能把“采到了数据”当作对齐证明，也不能把播放静音时的零值一律判成断线。

| 任务 | 操作 |
|---|---|
| 通话所有者 | 在任务栈外依次持有 Port、`vfs::afe::EspSr` 和 `vfs::afe::Audio audio(port, engine)`，传给 `Device::begin`。只有它可驱动设备、WSS 和板级 I/O。`write` 的参数与返回值单位都是字节 |
| 独立处理任务 | 持续调用 `audio.process()`，每次至多处理一块输入并交回一帧。闭麦时仍需运行以释放旧 DSP。建议初始调度间隔 1–2 ms，实测再校准。禁止与另一个采集器并行读取同一麦 |
| 停止 | `Device::hangup` 清上行与本地采播。等处理任务完成最后一次 `process()` 并退出，再依逆序释放对象。ESP-SR 调用、板级 I/O、网络发送均在队列锁之外 |

**故障边界**。以下为本实现的保护值。板上处理时间、堆峰值、DMA、任务栈、漂移、实际听感和双讲均需实测。

| 事件 | 行为 |
|---|---|
| 未验证参考、对齐错误、初始化或处理失败 | 拒绝启采或关闭本次通话，保留 `audio.error()`。不自动旁路为原始上行。创建处理器等待上限 1 s，等待时不提交麦克风数据 |
| 闭麦、断线、输入代次改变 | 撤销处理请求，清空排队输入及结果，停止接收新麦克风样本。处理任务丢弃过期返回并清除旧算法状态。开麦重建。只取消旧播报时保持输入 |
| 输入队列 4 × 10 ms 或输出队列 2 × 20 ms 满、已采首样年龄超过 100 ms、运行中连续超过 100 ms 无帧、硬件报告丢样 | 丢弃旧段，发 `input_audio.gap`，换输入代次重新对齐。首次新鲜有效帧前再次失步则结束通话。与会话层 5 帧上行队列分开 |
| 运行观测 | `audio.metrics()` 只给块长、处理错误次数及最近原因、间断次数、最大帧龄。样点时标验证连续性，不能自行证明声学对齐 |

**可复验范围**。从项目根运行 `./sdks/esp32/tests/afe.sh`（需要 `ESP_CJSON_COMPONENT`），用合成 MR、测试处理器和真实 C++ 会话检查换代、拥塞、闭麦、时间回绕和 24 kHz 播放。运行 `./sdks/esp32/tests/link.sh` 检查发布包的 ESP32-S3 库、实际乐鑫依赖、最终 ELF 符号及大小。两者都不访问串口。

| 依赖 | 选型与使用范围 |
|---|---|
| [ESP-SR 2.4.7](https://components.espressif.com/components/espressif/esp-sr/versions/2.4.7/dependencies?language=en) | 选用官方 AFE 的 AEC 和 NS 模块。完整 SR 工厂即使禁用唤醒也会链接唤醒符号，因此本路径仅链接所需模块。受 [ESPRESSIF MIT](https://github.com/espressif/esp-sr/blob/2f8c4b0459db5bbb39abd77adae27962d6d94bcb/LICENSE) 限制，仅用于乐鑫产品 |
| [ESP-DSP 1.8.0](https://components.espressif.com/components/espressif/esp-dsp/versions/1.8.0) 和 [dl_fft 0.8.0](https://components.espressif.com/components/espressif/dl_fft/versions/0.8.0) | 分别为 Apache-2.0、[MIT](https://github.com/espressif/esp-dl/blob/1ab1e264d4270bfad6a45760ea19273dca0cedfc/LICENSE)。宿主按注册表原包准备，保留版权、许可及适用的 NOTICE。交付包不复制三者的算法库或模型。离线 CMake 用转接组件让 `cjson` 与 `espressif__cjson` 共用同一份库 |

<a id="es3c28p"></a>

## ES3C28P · 2.8 英寸竖屏

旧板使用 ESP32-S3、16 MiB Flash 和 8 MiB PSRAM。第一槽为 ESP-SR 版，第二槽保留已验证待机显示和接听触控的应用。下表参数仅适用于这块板。

[构建与部署](../../docs/deploy/esp32.md#es3c28p) · [板级配置](watch16/es3c28p/) · [通话入口](watch16/main/watch.cpp)

| 接口 | 本板配置 |
|---|---|
| [选择与保护](watch16/main/ota_slot.hpp) | `es3c28p-16-dual-ota` 按已核验的非活动槽单独构建，要求 `5E 40 18` 和两个 2 MiB 槽。应用先核对芯片、容量、PSRAM、实际运行槽与另一槽，再挂载。上电显示不启麦 |
| [共享总线](watch16/es3c28p/es3_bus.cpp) | I²C0，SDA16、SCL15，功放 GPIO1 低有效，初始锁存高电平。ES8311 地址 `0x18`，FT6336G `0x38` |
| [显示与触控](watch16/es3c28p/es3_panel.cpp) | ILI9341V 240×320，SPI2 20 MHz，MOSI11、MISO13、SCLK12、CS10、DC46、背光45，屏复位共 EN。BGR、屏 X 镜像，触控坐标保持原向。FT6336G 复位18、中断17，单触点轮询 |
| [采播](watch16/es3c28p/es3_audio.cpp) | I²S0 Philips，MCLK4、BCLK5、WS7、播放8、采集6。24 kHz 同步双槽，左 ADC、右 DAC 数字参考，经已有转换器向 AFE 提供 16 kHz。协议下行 24 kHz。没有第二只麦克风或 ES7210 通道 |
| [本地控制](watch16/host.py) | 先匹配板型和运行槽。S 读显示与触控状态。A 选择 D 纯合成或点按后的 E 声学对照、N 近讲与 P 扫频。U 握手返回 WLAN1，仅授权下一条请求。K 配置或替换，G 只读状态，F 忘记，L 使用已存网络发起本次通话。每次通话还须点按、实测参考时差及新票 |
| [网络存储](watch16/es3c28p/es3_store.cpp) | 仅在 64 KiB 的 nvs 分区中使用 btk_voice/wpa2_v1。WPA2 网络先关联并取得地址，再以单条记录保存 SSID 和派生 PSK；提交后读回。连接失败重新加载原配置，存储写回不确定时关闭无线并报告。驱动运行配置只在 RAM，通话凭据不写入 Flash |
| [网络隐私](../../docs/deploy/esp32.md#wifi) | 上电自动恢复网络，不发起业务连接或麦克风采集。PSK 具有入网权限，仅通过可信 USB 下发。未加密的存储无法抵御物理读取。忘记只删除本应用的键，不格式化分区 |

**采音启动**　通过单次计划并点按接听后，功放静音、RX 关闭，ES8311 先稳定 300 ms，可随时取消。等待发生在开麦前，不删除开麦后的前几帧。通话还须通过服务端握手。检查程序在第一段结束后关 RX、静音，保持时钟至第二段，退出时关闭总线。

| [ES8311 寄存器](https://files.waveshare.com/wiki/common/ES8311.user.Guide.pdf#page=27) | 本板设定 |
|---|---|
| 0x0E、0x14 | 读回确认模拟 ADC 和 PGA 启用，选择 [MIC1 差分输入与 30 dB PGA](https://files.waveshare.com/wiki/common/ES8311.user.Guide.pdf#page=20)。CODEC 以十进制报告寄存器原值 |
| 0x15、0x16 | 关闭 ADC 数字渐变，ADC_SCALE 设为 7（42 dB），逐项读回。调整的是数字增益，不能据此推断麦克风灵敏度或信噪比 |
| 0x17、0x44 | RX 关闭时 ADC 数字音量为 0，开启时设 0xBF。0x44 校验为 0x58，参考来自片内 DAC。扬声器音量维持 −24 dB |

[本地声学检查](watch16/es3c28p/es3_check.cpp)与通话共用 MR 适配、重采样、ESP-SR AEC、NS 和[上行电平补偿](watch16/es3c28p/es3_audio.hpp)。采集时 RX 与数字 ADC 音量联动，切换校验 0x17。数字静音不证明模拟偏置断电。近端原音仅用于端上瞬时计算，不能从 USB 取回。

| 证据 | 读法 |
|---|---|
| 处理节拍 | D、E 的 DSP 和采播任务分离，FIFO 最多 4 个 10 ms 输入块。`IO` 的 rx 为 16 kHz 块数，tx 为 24 kHz 样点数，dma 为发送完成块计数，max_gap_us 是两次轮询之间的最大间隔。stop 依次为 0 正常、1 初始化、2 挂断、3 超时、4 RX 溢出、5 输入异常、6 队满、7 输出异常、8 DSP、9 收尾。失败样本单列 |
| [校准](watch16/es3c28p/es3_route.hpp) | 24 kHz 下三个 1,024 点窗口，`tx_corr` 比对周期激励和右槽，`mr_corr` 比对左右声道，两项为去直流后绝对相关的千分值。搜索 ±120 样点，边界值不通过，正值表示参考领先。每窗须无削波、两路 RMS ≥5、TX 相关 ≥800、麦参相关 ≥180。三窗主峰跨度 ≤3 时取中位数。若主峰发生互换，仅在三窗都存在位置、极性逐一相同的两个独立峰，副峰相关 ≥180 且至少为主峰的 90% 时，取较早峰。单峰漂移超限或证据不足停止。只用于此次本地试验，不写回通话配置 |
| `BAND` | i=0…5 依次为起始、远端适应、远端稳定、近讲窗口、重叠窗口、尾部。m/r 是 16 kHz 对齐输入 RMS，aec/ns 为两级处理后的 RMS。按同一稳态段计算 20 log10(m/aec) 和 20 log10(m/ns)，零分母不报无限增益。in_peak/out_peak 是每段处理前后最高 20 ms 帧 RMS。hits 使用与 VFS 相同的均方能量条件（≥500²）统计处理后帧数，只用于观察。首个越阈块 first/after 使用峰值 ≥200，输入粒度 10 ms，输出 20 ms。二者均不能代签语音首字保留 |
| `LEVEL` | 对同一帧比较 `BAND` 的 NS 输出与实际上行电平。逐样点放大 2.5 倍（约 8 dB），放大后绝对值超过 16,384 时平滑限幅，不改麦克风原始输入、参考或播放音量。检查每段 samples 与 out 一致，比较 max_frame、hits 和 clip。补偿也会抬高底噪，须单独检查安静和仅回放窗口。提高电平不等于改善信噪比 |
| SYNC 与 TONE | SYNC 标出点按校准后的采播启动点。独立声源可在近讲和重叠窗口播放同一短音。TONE 给出各段中 1 kHz 分量在原始输入、AEC 后和 NS 后的 RMS、峰值及首次达到 60 的相对时间（10 ms 粒度，−1 为未达到）。仅用于定位测试音，不改变麦克风增益或开轮阈值。无独立声源时不能归因为近讲 |
| 解释限制 | 右槽为片内 DAC 数字参考，不能当作模拟回采。分段按测试激励命名，无真人或独立近端声源时不能据此判通过双讲。板上合成数据、真实采播与完整通话分开签收 |

<a id="watch16"></a>

## 2.06 手表应用 · 16 MiB 候选

[构建、校验与上板条件](../../docs/deploy/esp32.md#watch16) · [应用入口](watch16/main/watch.cpp) · [本地配置](watch16/host.py)

以用户产品图、[V1.0 原理图](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/blob/3de8684cc3b27a8b6aa920157ecf399287528181/hardware/schematic/ESP32-S3-Touch-AMOLED-2.06-Schematic-V1.0.pdf)和[厂测 BSP](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/tree/3de8684cc3b27a8b6aa920157ecf399287528181/examples/factory/components/waveshare__esp32_s3_touch_amoled_2_06)核对外围。实测容量优先。独立工程选择 `ws206-v1-16-dual-ota`，每次显式指定 `ota_0` 或 `ota_1`。保留参考工程的 32 MiB 检查。

[双槽表](watch16/partitions.csv)按实机只读结果核准，不能沿用厂测单槽。两份应用各绑定自己的版本、[运行槽与板型标识](watch16/main/ota_slot.hpp)。[上游板级实现](https://github.com/78/xiaozhi-esp32/blob/v2.6.0/main/boards/waveshare/esp32-s3-touch-amoled-2.06/esp32-s3-touch-amoled-2.06.cc)支持核对总线与屏幕参数。其主动配置 PMU 的行为不外推到本工程。不能用上游音频处理效果代签本机 AFE。

| 路径 | 连接及运行约束（GPIO 以 MCU 为准） |
|---|---|
| [供电与总线](example/main/ws206_mount.cpp) | I²C0 SDA 15、SCL 14，共用 AXP2101、触控和两个编解码器。只读核对 PMU `0x34`、ALDO1（A3V3）和 ALDO2（经 R10 控制 DSI_PWR_EN）均已开且配置 3.3 V。不写 PMU、不驱动 GPIO10 或 BOOT0，不用 SD、IMU、RTC |
| [屏幕与触控](example/main/ws206_panel.cpp) | CO5300 410×502，QSPI D0–3 为 4–7，CLK 11、CS 12、RST 8，列偏移 22。FT3168 `0x38`、RST 9，轮询单触点。保留 TE 13、INT 38。首帧后按[厂测换算](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/blob/3de8684cc3b27a8b6aa920157ecf399287528181/examples/factory/components/waveshare__esp32_s3_touch_amoled_2_06/esp32_s3_touch_amoled_2_06.c#L532-L578)设 40% 亮度。芯片寄存器 `0xA0=0x03` 取自[厂商 Arduino 头文件注释](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/blob/3de8684cc3b27a8b6aa920157ecf399287528181/examples/arduino/libraries/Arduino_DriveBus/src/touch_chip/Arduino_FT3x68.h#L56-L76)，须实板核对 |
| [采播](example/main/ws206_idf.cpp) | MCLK 16、BCLK 41、WS 45、ES7210 → DIN 42、DOUT 40 → ES8311，PA 46。24 kHz TX 双声道共用时钟，RX 四槽 TDM。切旧播报时先关功放，保持采集时钟，等 4+1 个 TX 完成事件清掉旧代。实际停声另测 |
| [回采和 AFE](example/main/ws206_mr.cpp) | 候选槽 0 为 MIC1，槽 1 为物理 MIC3 回采，槽 2 为 MIC2。实测确认后才按时差对齐前两槽，连续重采样为 16 kHz MR，经 AEC 和 NS 后上行，播放仍为 24 kHz。失效不直传原始麦克风 |
| 内存与控制 | 128 KiB LVGL 池放 PSRAM，单个 12 行 RGB565 绘制缓冲 9,840 B。单一任务管理会话，独立任务处理 DSP 和 UI。接听前校验本次计划，挂断清空字幕、按钮和配置 |

应用先检查芯片、容量、应用槽和 USB 选板，再挂载板级外设。供电读回和触控 ID 均比公版示例严格，不符即停。实际参考的来源和时差依赖操作者核实，软件只能识别可观测的数字间断。按钮、屏触或模拟 DMA 成功均不能证明声学有效。

## 参考板和接口

参考 Waveshare ESP32-S3-Touch-AMOLED-1.8 V2（CO5300、ES8311），16 MiB Flash、8 MiB 八线 PSRAM。

音频参数依据这款 V2 的板级配置和 ES8311 双工驱动。引脚按 ESP32-S3 视角列出。

| 通道 | 约定 |
|---|---|
| I²S0 主机 | MCLK 16、BCLK 9、WS 45、DIN 10、DOUT 8。共用 24 kHz 时钟，16 位单声道 |
| I²C0 与功放 | SDA 15、SCL 14、PA 46，ES8311 使用组件默认地址 |
| 按键 | BOOT GPIO 0，低电平按下。无屏时按下并松开后连接 |
| 采播 | 每 480 个采样经双相 33 抽头 FIR 转成 320 个 16 kHz 上行样本。下行 24 kHz 直接播放。DMA 每块 120 个采样，共 4 块 |

宿主负责板级供电、PMIC、扩展器及总线所有权。独立示例假定电源轨已就绪且 I²C0、I²S0 未被占用。

已有屏幕固件若与音频共用总线，应实现 `vfs::Audio` 复用现有板级驱动，避免重复创建总线。此 1.8 参考驱动不含 AEC、唤醒、说话人识别或本地模型。实际外放双讲、近端回声和路由须上板验证。

<a id="ws206-bsp"></a>

### 2.06 售卖板核对（T043，未激活）

[厂商文档](https://docs.waveshare.net/ESP32-S3-Touch-AMOLED-2.06/)列出的 31957 / 31958 不能用来判断 PCB 版次。[Wiki](https://www.waveshare.com/wiki/ESP32-S3-Touch-AMOLED-2.06) 与[厂测 BSP](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/blob/3de8684cc3b27a8b6aa920157ecf399287528181/examples/factory/components/waveshare__esp32_s3_touch_amoled_2_06/include/bsp/esp32_s3_touch_amoled_2_06.h)给出以下公版参考值。

| 核对项 | 2.06 对照值 |
|---|---|
| 主控和电源 | ESP32-S3R8，32 MB Flash，8 MB PSRAM，AXP2101 |
| 显示和触摸 | 410 × 502 CO5300，CLK 11、CS 12、数据 4–7、复位 8。FT3168 中断 38、复位 9，I²C SDA 15、SCL 14 |
| 音频 | ES8311 播放、ES7210 采集。MCLK 16、BCLK 41、WS 45、DOUT 40、DIN 42、PA 46。共时钟下须核对 RX 时隙与实际麦克风通道 |

**不能套用上面的 1.8 V2 配置。** 其 DOUT 8、BCLK 9 对应 2.06 的屏幕和触摸复位。容量和主机方屏预览均不能证明外设型号。旧手表的 16 MiB 适配仅走上面的候选核验流程。

[厂测通道定义](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/blob/3de8684cc3b27a8b6aa920157ecf399287528181/examples/factory/components/bsp_extra/include/bsp_board_extra.h#L24-L48)与[录音路径](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/blob/3de8684cc3b27a8b6aa920157ecf399287528181/examples/factory/components/Recorder/Recorder.cpp#L565-L566)用于确定时隙。`ws206-lab` 只供离线构建与数字回放。

| 接入点 | 已有逻辑 | 实板还需提供 |
|---|---|---|
| `vfs_board_ws206()` | 缺少 `Bus206` 时示例在联网、采音前退出，不沿用参考板的按键和音频引脚 | 核准电源和引脚后实现按键、非阻塞总线、静音清空 RX、清播放及 DMA 完成计数 |
| `Audio206` | 24 kHz 四槽，暂取 0、2 的均值，排除参考槽 1 和空槽 3。播放复制到左右声道 | 测量相位与弱音损失，确认共时钟和欠载补零。排除参考槽不能消除声学回声 |
| `vfs_board_open_display()` | 缺少显示钩子走无屏。独立 LVGL 任务显示同轮字幕修订、独立聊天板和图标控件 | 提供总线、面板刷新、触摸和时钟，完整中文字库可由 `vfs_board_call_font()` 提供 |

#### 回声参考与板级选择

| 路径 | TDM 接收顺序 → 使用顺序 | 限制 |
|---|---|---|
| [厂测处理器输入](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/blob/3de8684cc3b27a8b6aa920157ecf399287528181/examples/factory/components/XiaozhiApp/XiaozhiApp.cpp#L2794-L2804) | 槽 0、2、1 → MIC1、MIC2、物理 MIC3 回采（MMR） | TDM 槽掩码和物理增益掩码分开，不能把物理 MIC3 当作槽 2 |
| [上游 2.06 配置](https://github.com/78/xiaozhi-esp32/blob/8b51b123bcbc4bd7877f5fcab326fb774bff4f78/main/boards/waveshare/esp32-s3-touch-amoled-2.06/config.h#L6-L9)及[双通道选取](https://github.com/78/xiaozhi-esp32/blob/8b51b123bcbc4bd7877f5fcab326fb774bff4f78/main/audio/codecs/box_audio_codec.cc#L199-L217) | 槽 0、1 → MIC1、回采（MR） | 可对照单麦与双麦，不能据此断定实板 AEC 有效 |
| [32 MiB 参考组件](example/main/ws206_audio.hpp) | 默认只上传 0、2 的均值，经 24→16 kHz 转换。可选 `RawInputObserver` 在混音前接收四槽只读视图 | 仅限本地非阻塞处理，视图只在回调内有效。未接入时不回调，不记录原始样本，闭麦不读取 |

`ws206-idf` 是显式选择的 [ESP-IDF 音频总线适配](example/main/ws206_idf.cpp)，依据 [V1.0 厂测 24 kHz 配置](https://github.com/waveshareteam/ESP32-S3-Touch-AMOLED-2.06/blob/3de8684cc3b27a8b6aa920157ecf399287528181/examples/factory/components/waveshare__esp32_s3_touch_amoled_2_06/esp32_s3_touch_amoled_2_06.c#L388-L412)。编入这一路径时不走 `ws206-lab` 的总线工厂。

1. 先核实实物型号和版次，板方才可提供 [`vfs_verified_ws206_v1`](example/main/ws206_idf.hpp) 的静态绑定。缺钩子、物理 Flash 不符 32 MiB、任一必需函数缺失则拒绝进入通话。容量本身不能确认板型。当前未提供板级绑定，禁止据编译成功写板。
2. 经接听与会话准入后，适配器独占一对 I²S 通道，四槽 TDM 接收和双声道 STD 发送。板方负责按键、电源、ES7210 与 ES8311、显示和触摸。编解码钩子不得重配、启停或并行读写该通道对，不可叠加另一个厂测 I²S / LVGL 主循环。核准前不能推定共时钟的实际帧宽和对齐正确。
3. 授权实测时分别核对仅近端、仅回放、双讲三种输入，观察各原始槽电平、参考延迟与漂移、下混衰减和近端保留。另用独立声学观测记录实际出声与停播，DMA 和 ACK 均不能替代。保存真实采样另需明确同意。

## 构建与验证

**以下仅用于参考板回归。** [ES3C28P 单应用](../../docs/deploy/esp32.md#build-es3c28p)只适用于该旧板。[通用 SDK 校验](../../docs/deploy/esp32.md#sdk)只验证组件包。

参考组件依赖组合为 ESP-IDF 6.1.0、Xtensa GCC 15.2.0、esp_websocket_client 1.8.0、esp_codec_dev 1.6.2、cjson 1.7.19~2。

IDF 6 的响应头回调用于核实服务端已选中 `vfs.v1`。基础主机测试需要 C/C++17、ASan、UBSan 及本地 cJSON 源码。

激活已有 ESP-IDF 工具环境后，先在终端将 `COMPONENTS` 设为已准备好的组件目录绝对路径，从项目根执行下列命令。

三个组件可以分别指定绝对路径，末级目录名需保留如下名称。脚本禁用组件管理器，既不拉取依赖也不操作串口。

```sh
cd sdks/esp32
export ESP_CJSON_COMPONENT="$COMPONENTS/espressif__cjson"
export ESP_CODEC_COMPONENT="$COMPONENTS/espressif__esp_codec_dev"
export ESP_WS_COMPONENT="$COMPONENTS/espressif__esp_websocket_client"
./tests/run.sh
./tests/inbox.sh
./tests/audio.sh
VFS_BOARD=ref18 ./build.sh
(cd release && shasum -a 256 -c SHA256SUMS)
```

`release/` 含已剥离调试信息的 `libvfs_voice.a`、公开头文件、示例 `vfs_call.bin`、引导程序与分区表。

在 `sdks/esp32` 使用已备好的 LVGL 9.5 源码，可另跑屏幕测试与 2.06 编译检查。以下命令不写板，不替换 `release/`。

```sh
export ESP_LVGL_COMPONENT="$COMPONENTS/lvgl__lvgl"
./tests/screen.sh
VFS_BOARD=ws206-lab ./build.sh
(cd .build/ws206-lab/artifacts && shasum -a 256 -c SHA256SUMS)
VFS_BOARD=ws206-idf ./build.sh
(cd .build/ws206-idf/artifacts && shasum -a 256 -c SHA256SUMS)
```

`tests/screen.sh` 使用同一份 C++ 控件在主机测试 240×240、320×320、410×502。显示任务只向会话任务递交按钮命令，绘制不持有会话锁。主机内存峰值与触控回放不能替代板上 DMA、堆栈余量和触摸实测。

静态库只适用于相同目标、ABI、IDF 组件和构建配置，集成优先从源码组件构建。独立示例使用大容量单应用分区，**不可将示例的引导程序和分区表套用到已有 OTA 设备**。`.build/` 是本地中间目录，不用于分发。

## 宿主接入

宿主按会话提供 `wss://<会话服务地址>:<端口>/vfs`、设备 ID、短期设备票据及信任 PEM。

连接用 `Device-Id` 和 `Authorization: Bearer`，不接受 URL 凭据、明文、证书跳过或其他子协议。

使用私有自签服务证书时，仅注入公有证书，连接地址须与 SAN 相符。宿主先校准系统时间并启用证书有效期检查。不要打开传输层的逐头调试日志。

```cpp
// audio 为宿主提供的 vfs::Audio，实现可选用前述 vfs::afe::Audio。
vfs::Device call;
if (!call.begin({uri, device_id, ticket, trust_pem}, audio)) return;
while (call.poll()) {
    // 此处消费同一任务收到的按钮事件，调用 mute(bool)、cancel() 或跳出循环。
    vTaskDelay(pdMS_TO_TICKS(2));
}
call.hangup();
```

每次新呼叫新建一个 Device，Endpoint 字符串及 Audio 的生命周期覆盖通话。所有公开操作由一个任务串行调用。WSS 回调只将消息送入有界队列。

闭麦立即清空待发音频、停 RX，保留下行和心跳。握手、断线和恢复中也锁定闭麦意图，进入通话先同步闭麦。仅在通话建立且开麦后才开始上传。独立声学测试始终不上传。

挂断先停止本地采播，再尽力发送结束通知。服务端未宣告续接时，失联停播停采，须以新票据重新发起。

下列按键时长仅适用于参考工程，不定义新板操作。参考工程使用宿主预置的网络、时间源与信任材料。屏幕接听或按键触发建连，按键短按（30–499 ms）切换闭麦，按满 1.2 秒挂断。屏上通话控件仅有麦克风、挂断。实质接话由会话服务在线判定，附和照常播放。

设备接入见 [ESP32 部署](../../docs/deploy/esp32.md)。设备不得接收模型凭据。

## 边界与证据

- 单条 WSS 使用一条消息一帧。上行 656 B，下行 976 B，尾帧按有效长度计。支持客户端分块回调和 WebSocket 连续分片，仅完整消息入队。拒绝乱序偏移、超 4096 B 的文本或超 976 B 的二进制消息，断开清空半包。通话在协商与接收 `conversation.started` 之前不采音。本地声学测试须单独授权点按。
- 采集队列 5 帧，超限报告缺口，作废积压并重启采集代次。音频播放起播 3 帧，尾段可提前排空，最多排队 12 帧，溢出取消旧回答。待发控制 8 条，入站邮箱 8 条，无法容纳关键控制时关闭或按已协商能力恢复。内存预算还需包含邮箱、TLS、任务栈和片内 DMA，目标板需另测堆低水位。
- 播放进度按最后一块数据写完后至少一整轮 DMA 完成估算，尾段补齐部分不计。该值不证明声学首声或静音时间。清除与取消同时匹配回复标识和代次，旧音频不会跨连接重放。候选期间不降音。逐字已听和物理回环仍待实测。
- 心跳仅接受当前待回执的数值型 `t`，过期回执不能清除失联计数。`response.done` 和 `response.output_audio.done` 只有明确的 `completed` 才排空播放。
  - 失败、缺少状态或未知状态立即清空剩余音频。主机用例逐项核对周期和最终回执的回复、内容项、代次、确认序号、已播上限和当前位置。
- `tests/run.sh` 直接读取 `../protocol/` 的三份黄金帧，覆盖时标、旧代、上下行拥塞、闭麦、挂断、能力拒绝、心跳及 30000/30001 ms 续接边界。
  - 合成控制轨迹只覆盖协议边界，真实服务需同时提供恢复令牌和有效重连身份。测试另查 1 kHz 通带与 10 kHz 衰减，未替代麦克风和扬声器实测。
- 当前设备适配层只能在 WSS 握手完成时观察到恢复，无法独立记录首次网络可达时刻。若网络中断 29 秒、鉴权与握手再用 4 秒，设备可能计为 33 秒。启用真实续接前须分离计时、核对授权续期并复测该边界。主机的 30 秒窗口检查不覆盖这项限制。

[嵌入式接入手册](../../docs/deploy/esp32.md) · [验收索引](../../docs/validation/README.md)

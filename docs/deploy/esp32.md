# ESP32 部署

[Voice86 B5.7P](#headless) · [旧板 ES3C28P](#es3c28p) · [2.06 英寸手表候选](#watch16) · [通用 SDK](#sdk)

<a id="headless"></a>

## 首验目标 · Voice86 B5.7P

**仅适用于原厂 B5.7P-v8 布局的无屏板。** 核对交接包、板上应用和实际分区。SW1 是通话按键，SW2 是独立深睡拨档。先接好外置天线、电池和扬声器，将 SW2 置于工作档，扬声器远离耳部。

| 项目 | 交接资料中的硬件定义 |
|---|---|
| 模组与存储 | ESP32-S3-WROOM-1U-N8R8，8 MiB Flash、8 MiB PSRAM |
| 按键与拨档 | SW1 接 GPIO2，低有效。SW2 接 GPIO15，低电平进入深睡，不作静音键 |
| 电源 | GPIO4 控制升压。保留 v8 的电池启动保护、运行保护和深睡时关闭升压的逻辑 |
| 音频总线 | 24 kHz 标准 I²S，双 32 位时隙并行收播，共用 WS（GPIO7）和 BCLK（GPIO8） |
| 输入与输出 | GPIO9 接 GSA3526H10-B26-5PI2S-JSM 数字麦克风，读取左时隙。GPIO16 为 TX，接 MAX98357A 驱动扬声器 |

### 构建和校验

在项目根目录进入 ESP-IDF 6.1.0 环境，使用 Xtensa GCC 15.2.0、CMake、Ninja 和 IDF Python。准备[组件注册表](https://components.espressif.com/)原包，保留 `CHECKSUMS.json`。此目标不依赖 LVGL 或 ES8311。

| 变量 | 绝对路径 |
|---|---|
| `COMPONENTS` | 含 `espressif__esp_websocket_client` 1.8.0 和 `espressif__cjson` 1.7.19~2 的父目录 |
| `ESP_SR_COMPONENTS` | 含 ESP-SR 2.4.7、esp-dsp 1.8.0、dl_fft 0.8.0 的父目录。缺少 dl_fft 许可时把 `ESP_DL_FFT_LICENSE` 指向[原版 MIT 文件](https://raw.githubusercontent.com/espressif/esp-dl/1ab1e264d4270bfad6a45760ea19273dca0cedfc/LICENSE) |
| `VOICE86_VAD_MODEL` | 默认读取 ESP-SR 2.4.7 原包的 `model/vadnet_model/vadnet1_medium/`。使用精简组件缓存时指向同版本模型目录，含 `_MODEL_INFO_`、`vadn1_data` 和 `vadn1_index`。构建会逐项核对原包摘要，模型随应用打包，无需写资源分区 |
| `VOICE86_COMMAND_MODEL` | 默认读取同版 ESP-SR 的 `model/multinet_model/mn5q8_cn/`。精简缓存需指向完整、未改动的中文量化模型目录。两个模型随应用打包 |
| `VOICE86_PROFILE` | 默认只做离线构建，产物标记 `NOT-FOR-FLASH`。仅当满足下表安装条件时设为 `v8-ota1` |
| `VOICE86_CUES` | 指向同版包中 `cues/` 的绝对路径。第二槽版必须通过全部原始 PCM 摘要校验。旧三段提示包不适用。默认离线构建可省略并使用短音 |

```sh
export IDF_VERSION=6.1.0
export ESP_WS_COMPONENT="${COMPONENTS:?}/espressif__esp_websocket_client"
export ESP_CJSON_COMPONENT="$COMPONENTS/espressif__cjson"
export ESP_SR_COMPONENTS="${ESP_SR_COMPONENTS:?}"
export VOICE86_OUT="$(mktemp -d)/build"
sh sdks/esp32/tests/voice86.sh &&
  sh sdks/esp32/voice86/build.sh &&
  (cd "$VOICE86_OUT/voice86-b57p" && shasum -a 256 -c SHA256SUMS)
```

### 从原厂 v8 安装到第二槽

使用独占 USB、稳定供电和 esptool 5.6。**只在取得写板授权且各步核对通过时继续**。构建清单不能代替实时预检。禁止使用旧板镜像、通用 IDF 烧录清单、整片擦除或强制写入。

| 步骤 | 操作与通过条件 |
|---|---|
| 确认原机 | 115200 串口发送 `?`，核对 `B57 v8`、`RUN=1 KEY=1 REC_READY=1 USB_HI=0 AUD_EN=0`。关闭串口终端。ROM 核对 S3、8 MiB 四线 Flash、8 MiB 八线 PSRAM。若安全启动、加密、受限下载或防回滚不符合无保护测试配置，停止 |
| 核对启动链 | 比较原厂包与在板引导、[分区表](../../sdks/esp32/voice86/partitions.csv)、第一槽应用和两份 OTA 选择记录。原厂第一记录序号 1、第二记录序号 0，均须校验有效。确认第一槽正在运行，第二槽全空，能通过 ROM 恢复选择记录 |
| 安装应用 | 校验 `manifest.json`、`SHA256SUMS` 和 `esptool --chip esp32s3 image-info` 的镜像头。仅将 `voice86-b57p-v8-ota1.bin` 写入第二槽，起点 `0x340000`，按扇区取整后末端不得超过 `0x670000`。校验整件回读摘要、原槽与两份选择记录后才可激活 |
| 激活与回退 | 按[原引导的 OTA 规则](https://docs.espressif.com/projects/esp-idf/en/v4.4.5/esp32s3/api-reference/system/ota.html)仅更新 `0xf000` 的第二条选择记录所在扇区，序号 2、有效 CRC，读回再复位。保留 `0xe000`、引导、分区、第一槽、共享 NVS 和资源。若不能正常启动，经 ROM 重新核对身份和原槽后，仅恢复原厂 `boot_app0.bin` 的第二个 4 KiB 扇区，再复位检查 `B57 v8`。此路径需要人工介入 |

**第一槽仍是已核实的原厂应用时，更新第二槽**。结束通话并确认 `call=0 mic=0 ticket=0`，等待提示音结束。重新核对原引导、分区、第一槽、两份选择记录与已知第二槽镜像（含空白尾部）。任一不符则停止。保持在 ROM 内，先恢复并校验原厂第二选择扇区，确保此时断电可从第一槽启动。再更新第二槽应用，若新镜像较短，仅将旧镜像剩余扇区填回空白。核对整槽、原槽及启动链后再按上表激活。不要把运行中的第二槽当空槽。

**检查存储空间**。用分区表核对应用槽和文件区的边界。通过芯片只读摘要确认各槽的镜像长度和空白尾部，并将 SPIFFS、崩溃记录区分别与等长全 `0xff` 比较。相等即为空，勿重复擦除。非空不代表无用，应根据归属单独处理，禁止整片擦除或格式化共享 NVS。第一槽是启动回退应用，清除它不会增加第二槽或文件区的容量。不要用应用清理工具改写 OTA 选择记录。

### 已安装应用的配置

使用 pySerial 3.5，独占可信 USB，`PORT` 指向已核准应用串口。先查 `slot=1`，结束通话，等提示音播完。首次配网前先做断网检查。`VFS_BIN` 在对应 Go VFS 的受信签票环境运行，使用同一 `VFS_RUNTIME_DIR`。准备[获准地址、设备 ID 和公开信任证书](vfs.md#4-端侧准入)，核对主机时间。在与签票端不同的主机上配置时须另备受信票据管道。

```sh
host=sdks/esp32/voice86/host.py
python3 -B "$host" --port "${PORT:?}" status
python3 -B "$host" --port "$PORT" wifi
python3 -B "$host" --port "$PORT" route --uri "${VFS_URI:?}" --device "${DEVICE:?}" --ca "${CA_PEM:?}"
python3 -B "$host" --port "$PORT" status
```

**同一可信主机连续试话**。在实际运行 Go VFS 的主机上，先核对板上路由、设备 ID、已核准的板端 IPv4 地址以及本实例的 `vfs.crt`。该主机须独占 USB。完成过配网与路由设置的板子直接执行下列命令，无需重写 Wi-Fi。将 `VFS_BIN` 和 `VFS_RUNTIME_DIR` 设为该实例使用的绝对路径，`BOARD_IP` 取自已确认的设备配网记录。

```sh
export VFS_RUNTIME_DIR="${VFS_RUNTIME_DIR:?}"
python3 -B "$host" --port "${PORT:?}" assist --peer "${BOARD_IP:?}" \
  --uri "${VFS_URI:?}" --device "${DEVICE:?}" --ca "${CA_PEM:?}" --issuer "${VFS_BIN:?}" --seconds 1800
```

- 看见 `issued` 后按一次 SW1，听到就绪音再说话。挂断后等下一次 `issued` 再拨。授权窗口内由 USB 宿主在空闲时为下一通取票，并在签发约 225 秒后更新尚未使用的票。票据一次性，服务端只认可 300 秒内签发的票。
- `service_unavailable` 时检查相同实例是否监听、证书是否匹配、签发器是否可用。同一证书恢复后自动再试。开发版 Go VFS 重启会换证，先通过可信途径核对新证书，再重跑 `route` 和 `assist`。不要跳过证书检查。短暂忙碌或状态缺失时等待新的有效状态。板端换地址、USB 拔线或进程退出后，先核对目标再重新运行。窗口仅控制补票，退出不会中断已建立的通话或立即吊销已发的票。
- `assist` 不启动服务、不改路由、不自动开麦。它检查受信端点 TLS 并调用指定签发器，模型和 WSS 还要实际通话验证。无可信 USB 宿主时，本版没有独立取票能力。

**仅配置下一通**。结束其他串口程序，在上述同一可信环境中执行一次，保持签发输出在管道内。

```sh
"${VFS_BIN:?}" ticket "$DEVICE" | python3 -B "$host" --port "$PORT" ticket
```

- `wifi` 在终端提示输入 SSID 和 WPA2 口令。替换网络复用同一命令，匹配目标网络且在 18 秒内取得地址才保存。失败后检查 `saved` 和 `ip`。只忘记本应用的 Wi‑Fi 用 `python3 -B "$host" --port "$PORT" forget-wifi --confirm`。
- `btk86` 命名空间分开保存 Wi‑Fi 和 VFS 路由。派生密钥具有入网能力，未加密 Flash 不能防物理读出。NVS 损坏或空间不足时停止配置，勿清空共享分区。
- `route` 只接受 `wss://<主机>[:端口]/vfs`，不带票据。更换路由或证书后重新签票。短票仅在 RAM，**每通都要有新票**，挂断、断网或重启后重新获取。Wi‑Fi 自动重连不自动开麦。

### 无屏验收与排错

SW2 低电平进入深睡。将 SW2 置于工作档，确认 `vd=1 mn=1` 后短按并松开 SW1。先在安静处低音量验证。看[本地指令](../../sdks/esp32/README.md#本地调音与电池查询)了解前缀、音量和电压口径。

| 入口 | 应检查的结果 |
|---|---|
| 完全断网，按 SW1 | 确认 `ip=0`。听完提示后 5 秒内说“调大音量”。另两次分别说“调小音量”“查询电量”。每次检查 `call=0`、`local` 返回 0、`hits` 增加 1，核对 `level`、`mv` 和实际播报。仅在本地窗口处理麦克风输入 |
| 已联网但无法通话 | `ip=1` 且无票或无路由时，短按听完本地提示后再说指令，不拨号。有票但服务不可达时会尝试握手。报错后若尚无新票，再按进入本地窗口。要拨号须排查路由、证书、时钟及补票状态 |
| 通话中调音或查询 | 单独说“设备”，听到确认音后再说一条指令。核对 `wake` 增加，`isolate=1` 时暂停上行，提示结束后恢复到新输入代次。若无确认音，当前仍是普通通话 |
| 就绪后通话中断 | 对照板端 `sent`（已写入的上行音频帧数）、`wait`（最长单次写耗时，毫秒）、`fail`（写失败标志）与 VFS 收帧、`input_audio.gap` 和关闭原因。板端写成功不能代替服务端收帧或扬声器出声 |
| 播报断续 | 对同一代次比较 VFS 发包和设备接收帧数 `rn`、最大到包间隔 `rmax`、播放页数 `tp`。页长 5 ms，`tz` 是中途没有新媒体的页数，含 1 ms 平滑过渡的空页也计入，`late` 统计有数据但补页不及，`tc` 是限幅样点数。实际杂音要另外听测 |
| 上行写入异常 | 通话前后对比 `dmafree`（当前空闲字节）、`dmamax`（最大连续块）和 `oom`（分配失败累计次数）、`oomdma`（其中明确要求 DMA 的次数）。`dma` 是历史低水位，不能单凭它认定内存耗尽。保留当次连接的写耗时与 VFS 最后收帧时间 |
| `saved=1 ip=1 route=1 ticket=1` | `ticket=1` 仅表示内存里有票，不能判断是否过期。`state=unavailable` 在下次拨号前可能仍是上次结果。确认本次新票后按 SW1，等待握手与短声校准，通过后听到就绪音再讲话。核对 `state=active`、`lag24`、下行、实质接话停旧声和挂断。`audio_fault` 时检查[播放参考](../../sdks/esp32/README.md#afe)，不直传未处理原音 |
| `probe=1` 或 `2` | 首次或自动重测后已通过本地校准。按键后松手，听到就绪音再说话。短校准声不代表已就绪 |
| `probe=-4` 或 `-5` | 首次或重测未通过。检查麦孔、扬声器及接线，保持安静，重新取票后再按一次。对照两段的延迟 `la/lb`、相关峰 `ca/cb`、竞争峰 `sa/sb` 及其位置 `xa/xb`、麦克风交流电平 `ma/mb` |
| 启动与起音 | `vd=-1` 为初始化中，`vd=0` 为模型未就绪，不能通话。继续前确认 `vd=1` 且 `vh>0`。按键通话时检查 `vn` 是否增长，讲话时再看 `vs` 和 `ve`。静音包不能证明麦克风收到语音 |
| 播放期间接话丢失 | 同步比对板端 `full/gaps`、VFS 实收和当前播放游标。`emax/nmax` 是 AEC 和降噪单次耗时峰值（微秒），`dsp/vstack` 是两任务最小剩余栈（字节）。`vskip` 只统计被替换的 VAD 观测副本，不能用作上行丢帧数 |
| 接通后无回答 | 确认 `mic=1`，对比按键前后的计数。若 `gaps` 增加，先查 `full`（处理队列满）、`stall`（采集超时）与 `age`（最长帧龄，毫秒）。若 `sent` 增长且采集连续，再核对 VFS 收帧、流式草稿、句末复核、最终提交、回答和首个非静音下行包。只有草稿时先看分歧与门控原因。收到音频后核播放游标和现场听感。重拨须有新票 |
| 断电重启或网络恢复 | 先确认 `saved=1 route=1 ip=1 call=0`。无宿主补票时应无可用票。有宿主时等本次 `issued`。USB 重连后重新核对板子与地址，必要时重开 `assist`。按键后以新握手结果为准 |
| `power_blocked` 或 `damaged=1` | 分别检查电池保护与 NVS 状态，不跳过保护。SW2 深睡后核对升压关闭和拨档唤醒 |

按[实板验收](../validation/acceptance.md#esp32-headless)单独验证原声、外放、双讲和长期运行。服务部署位置不增加运行模式。

以下第 1–4 节的命令和参数**仅用于已核准的 ES3C28P 旧板**。第 5 节的手表候选与通用组件包也不能直接用于新板。

<a id="es3c28p"></a>

## 1. 核对旧板 ES3C28P

[构建](#build-es3c28p) · [安装与回退](#usb) · [配网](#wifi) · [验收](#check) · [接入 VFS](#call)

| 目标 | 必须匹配 | 构建入口 |
|---|---|---|
| [ES3C28P](../../sdks/esp32/README.md#es3c28p) | ESP32-S3 v0.2，16 MiB Flash（`5e4018`），8 MiB 八线 PSRAM，ILI9341V 240×320、FT6336G、ES8311 | `es3c28p-16-dual-ota` |
| [2.06 英寸手表候选](#watch16) | 16 MiB 双槽变体，CO5300、FT3168、ES7210 和 ES8311。分区与驱动不同 | `ws206-v1-16-dual-ota` |
| [集成自己的前台](#sdk) | 自备板级驱动和 ESP-IDF 宿主 | 通用 C++ SDK，不能直接烧写 |

只操作已识别的板。USB 端口名或容量相同不能证明板型相同。先结束通话，独占串口。核对芯片、Flash、保护状态和[ES3C28P 分区表](../../sdks/esp32/watch16/es3c28p/partitions.csv)或[手表分区表](../../sdks/esp32/watch16/partitions.csv)。不匹配或无法确认时停止安装。

<a id="build-es3c28p"></a>

## 2. 构建 ES3C28P 应用

在项目根目录启动 ESP-IDF 6.1.0 环境，使用 Xtensa GCC 15.2.0、CMake、Ninja 和 IDF Python。串口检查需 pySerial、esptool 5.6。准备[组件注册表](https://components.espressif.com/)原包和 `CHECKSUMS.json`，将下列变量设为组件父目录的绝对路径。

| 变量 | 组件和版本 |
|---|---|
| `COMPONENTS` | esp_websocket_client 1.8.0、cJSON 1.7.19~2、esp_codec_dev 1.6.2、LVGL 9.5.0、esp_lcd_ili9341 2.1.0 |
| `ESP_SR_COMPONENTS` | ESP-SR 2.4.7、esp-dsp 1.8.0、dl_fft 0.8.0。若 dl_fft 缺少许可文件，将 `ESP_DL_FFT_LICENSE` 指向[原始 MIT 文件](https://raw.githubusercontent.com/espressif/esp-dl/1ab1e264d4270bfad6a45760ea19273dca0cedfc/LICENSE) |

```sh
export ESP_WS_COMPONENT="${COMPONENTS:?}/espressif__esp_websocket_client"
export ESP_CJSON_COMPONENT="$COMPONENTS/espressif__cjson"
export ESP_CODEC_COMPONENT="$COMPONENTS/espressif__esp_codec_dev"
export ESP_LVGL_COMPONENT="$COMPONENTS/lvgl__lvgl"
export ESP_ILI9341_COMPONENT="$COMPONENTS/espressif__esp_lcd_ili9341"
export ESP_SR_COMPONENTS="${ESP_SR_COMPONENTS:?}"
export VFS_BOARD=es3c28p-16-dual-ota VFS_WATCH_SLOT=ota_0
export VFS_WATCH_OUT="$(mktemp -d)/es3c28p"
./sdks/esp32/tests/afe.sh && ./sdks/esp32/tests/watch16.sh &&
  ./sdks/esp32/watch16/build.sh
```

以下示例针对第一槽。核对构建输出，再用独立交付清单中的 `APP_SHA256` 验证应用。任意一步失败都应停止。

```sh
APP="$VFS_WATCH_OUT/idf/botinkit_voice_watch16.bin"
TABLE="$VFS_WATCH_OUT/idf/partition_table/partition-table.bin"
(cd "$VFS_WATCH_OUT/NOT-FOR-FLASH" && shasum -a 256 -c SHA256SUMS) &&
  python3 -B sdks/esp32/tests/watch16_image.py "$APP" "$TABLE" ota_0 es3c28p-16 &&
  python3 -B sdks/esp32/watch16/check_candidate.py "$APP" "$TABLE" \
    --board es3c28p-16 --slot ota_0 --expected-sha256 "${APP_SHA256:?}"
```

<a id="usb"></a>

### ES3C28P 安装与回退

仅更新单应用。构建自检只验证文件，不判定实板可写。禁止整片擦除、强刷、使用 IDF 默认烧录清单或覆盖引导、分区表、NVS、PHY 和资源区。

1. 确认串口指向目标板，无其他操作者。用 `esptool --chip esp32s3 --port "${PORT:?}" --before usb-reset --after hard-reset --no-stub flash-id` 在本机核对 Flash。不要分享含设备标识的输出。
2. 由板级安装器核对启动日志、两份 OTA 选择记录及 CRC、应用头、独立摘要和可启动的回退槽。ES3C28P 两槽各 2 MiB，第一槽起点 `0x20000`，第二槽起点 `0x220000`。更新第一槽前必须确认第二槽可启动且正在运行。
3. 只写与非活动槽绑定的应用，扇区向上取整，不能越界。回读并比对镜像、槽尾、引导、表和回退槽，确认原引导版本后再激活。若原引导为 v5.5.2，按[该版本选槽规则](https://github.com/espressif/esp-idf/blob/v5.5.2/components/bootloader_support/src/bootloader_utility.c#L379-L470)更新对应选择记录。复位后核对实际启动地址与 `display`。
4. 无自动回滚时，保留另一份有效记录及回退应用。若启动失败，先核对两槽和选择记录，再恢复已验证的原选槽状态。没有匹配安装器、选槽依据或回退路径时，只做离线校验。

<a id="wifi"></a>

## 3. ES3C28P 配置、替换和忘记 Wi‑Fi

以下命令用于支持 `WLAN1` 的 ES3C28P 第一槽应用。将 `PORT` 设为核对过的设备串口。通话中不要另开串口，USB 打开时可能触发复位。

```sh
voice_board() {
  python3 -B sdks/esp32/watch16/host.py "$@" \
    --port "${PORT:?}" --confirm-board es3c28p-16 --slot ota_0
}
voice_board display
voice_board wifi
voice_board wifi-status
```

| 操作 | 做法与判断 |
|---|---|
| 首次配网或替换 | 在交互终端运行 `voice_board wifi`，按隐藏提示输入 2.4 GHz WPA2 个人网络的 SSID 和口令。只有成功关联、取得 DHCP 地址并写后读回，才返回 `SAVED linked=1 dhcp=1`。新网关联失败会恢复之前的配置 |
| 验证重启 | 正常重启或断电后重新上电，仅运行 `voice_board wifi-status`。检查 `store=1 saved=1 auto=1 linked=1 dhcp=1`。查询最长等待约 20 秒，已有配置但未取得地址会报超时。`auto` 表示从 Flash 恢复，`linked` 和 `dhcp` 分别验证关联和地址 |
| 忘记网络 | 确认目标后运行 `voice_board forget-wifi --confirm-forget`。收到 `FORGOT` 后重启，验证 `saved=0 linked=0 dhcp=0`。只删除本应用的网络配置 |

macOS 的 `wifi-status` 会避免主动切换复位线，其他命令仍可能重启设备。用 `reset` 和 `up_ms` 核对启动原因和运行时间。拔下 USB 后若仍有电池供电，不能据此判断冷启动。

**凭据边界**　只使用可信 USB。板上 `nvs` 分区（`0x420000`，64 KiB）的 `btk_voice/wpa2_v1` 仅存一个 SSID 和该网的派生密钥。密钥可用于入网。未启用 Flash 或 NVS 加密时无法防止物理读出。忘记网络不等于全介质安全擦除。VFS 地址、证书、设备 ID、校时参数和短票均不随配网保存。

<a id="check"></a>
<a id="4-专用实验板的联调清单"></a>

## 4. ES3C28P 验收与排错

| 命令 | 现场检查 |
|---|---|
| `voice_board display` | 核对板名、槽号及 `frame=1 touch_ready=1 codec_boot_ack=1`，再目检画面。控制器响应不能证明触控与收音正常 |
| `voice_board dsp` | 仅在芯片上跑合成数据。检查 `stop=0`、`error=0`、六段统计及 `ENDED` |
| `voice_board acoustic` | 保持正面 MIC 孔无遮挡。看到 `TAP` 后两分钟内轻点绿色按钮，第一段保持安静，第二段按测试安排提供近端声源。只回传[板上统计](../../sdks/esp32/README.md#es3c28p)，不发音频。对照 `BAND` 与 `LEVEL`，检查参考对齐、仅回放残留、噪底、削波和近讲保留。人声首字与双讲另做通话验收 |
| `voice_board near` / `voice_board sweep` | 按需单独检查短时麦克风能量或扫频。均需新点按。时差提示不直接用于通话 |

- **串口无响应**　关闭串口监视器，核对端口、供电及数据线。需要进下载模式时按本板说明操作。正常复位后先检查 `display`。
- **有配置但未联网**　看 `up_ms`、`reason`。刚启动时等待 DHCP，保持同一串口连接观察。核对信号、频段及认证方式。仅支持 WPA3 的网络不能使用此派生密钥。
- **存储不可用或结果不明**　`store=0` 或 `FAIL storage_uncertain` 时停止写入，重启后先查状态。不格式化共享 NVS。
- **只响一段**　若校准未通过，固定扬声器、麦克风和板子位置，检查遮挡与环境声。不要猜参考偏移或上传未经处理的原音。

<a id="call"></a>
<a id="3-由宿主调用"></a>

### ES3C28P 接入 VFS

完成配网和声学验证后，准备可信公开 PEM、批准的校时源和 WSS 入口。把 `SIGNED_TICKS` 设为实测的 **24 kHz 样点偏移**，参考先到为正，ES3C28P 范围为 −119 至 +119。

```sh
voice_board call --ca "${PUBLIC_PEM:?}" --measured-ref-lead "${SIGNED_TICKS:?}"
```

在本机按提示输入 VFS 地址、设备 ID、校时源。看到 `TAP` 后点按接听，等待挑战，再输入本次短票。仅在获准的通话中核对实际转写、播放、闭麦与挂断。拿到 DHCP 地址不能证明 VFS 可用。

<a id="watch16"></a>

## 5. 其他目标

### 2.06 英寸手表候选

使用[手表 BSP](../../sdks/esp32/README.md#watch16)和[专用分区表](../../sdks/esp32/watch16/partitions.csv)。两槽起点分别为 `0x20000`、`0x410000`，每槽 `0x3f0000` 字节。核实 PCB、供电、保护状态及原始槽位后，复用第 2 节的依赖，省略 ILI9341。仅做候选构建时设定明确的 `VERIFIED_SLOT`。

```sh
export VFS_BOARD=ws206-v1-16-dual-ota VFS_WATCH_SLOT="${VERIFIED_SLOT:?}"
export VFS_WATCH_OUT="$(mktemp -d)/watch"
./sdks/esp32/watch16/build.sh &&
  python3 -B sdks/esp32/tests/watch16_image.py \
    "$VFS_WATCH_OUT/idf/botinkit_voice_watch16.bin" \
    "$VFS_WATCH_OUT/idf/partition_table/partition-table.bin" "$VERIFIED_SLOT"
```

安装前另用手表板型、独立摘要和真实非活动槽做 `check_candidate.py` 核对。已安装且可安全挂载时，`host.py` 传 `--confirm-board ws206-v1-16 --slot "$VERIFIED_SLOT"`。手表使用临时通话配置，不支持上述保存或忘记网络命令。

<a id="sdk"></a>

### 通用 SDK

宿主接入 [C++ 组件](../../sdks/esp32/README.md#afe)，为实际板实现 [vfs::Audio](../../sdks/esp32/components/vfs_voice/include/vfs_device.hpp)。启用 AFE 时必须先确认同步播放参考，失效时停止上行，不直传原始音频。保留依赖许可与 NOTICE，ESP-SR 仅用于乐鑫产品。组件包校验示例：

```sh
: "${VOICE_SDK:?请先设置 VOICE_SDK 为包含 SHA256SUMS 和 verify.py 的组件包目录}"
(cd "$VOICE_SDK" && shasum -a 256 -c SHA256SUMS && python3 -B verify.py)
```

组件包不含可刷镜像。集成时按[链接示例](../../sdks/esp32/tests/link/main/CMakeLists.txt)核实 ABI、板级配置与实时内存余量。

# Botinkit-Voice

小婷是一款语音生活助理。通话中可以接着问、打断回答或改主意，也可以请她查网页，把已交办的任务留到挂断后处理。项目处于开发验证阶段，各端支持范围见[部署指南](docs/deploy/README.md)。

[使用示例](demo/homecoming/演示脚本.md) · [架构](docs/architecture/README.md) · [文档](docs/README.md) · [贡献指南](CONTRIBUTING.md) · [开发约定](AGENTS.md)

## 快速开始

在仓库根目录运行以下检查。需要 Go 1.22 或更高版本和模块依赖，无需接入模型或打开麦克风。

```sh
services/vfs/build.sh test
(cd sdks/go && go test ./...)
```

体验完整通话时，先按[模型接入](docs/deploy/model.md)配置 ASR、LLM 和 TTS，再启动 [VFS](docs/deploy/vfs.md)。模型凭据只留在服务端。首次部署请根据[对应平台的手册](docs/deploy/README.md)设置模型、证书与工具路径。仓库只提供配置模板，不含可直接连接的服务账号。

- **Mac** 按[桌面端安装步骤](docs/deploy/go.md#mac-workspace)启动独立客户端和 Docker VFS。先用[数字联测](demo/homecoming/自动联测.command)检查通话链路，再用[实际客户端](demo/homecoming/启动晚餐.command)核对收音、外放和打断。
- **其他客户端** 选择 [Web](docs/deploy/web.md)、[Go](docs/deploy/go.md)、[Android](docs/deploy/android.md) 或 [ESP32](docs/deploy/esp32.md)。同一通话只启用一个采播来源。

## 项目结构

| 路径 | 职责 |
| --- | --- |
| [services/vfs](services/vfs/) | 会话、媒体、模型适配、工具执行与后台任务 |
| [services/memory](services/memory/) | 独立记忆模块 |
| [sdks](sdks/) · [web/app](web/app/) | 客户端、原生宿主与网页界面 |
| [contracts/v1](contracts/v1/) · [sdks/protocol](sdks/protocol/) | 模块契约、媒体帧和控制事件样本 |
| [fixtures/audio](fixtures/audio/) · [demo/homecoming](demo/homecoming/) | 合成测试输入与实际通话演示 |
| [specs](specs/) · [docs](docs/) | 需求、计划、任务与技术手册 |

客户端负责采播与即时停播。VFS 接收音频，经流式转写和整句复核交给对话模型。工具和后台任务独立核对执行回执。听见小婷说“已完成”时，还应能在目标应用或任务记录中看到相应结果。

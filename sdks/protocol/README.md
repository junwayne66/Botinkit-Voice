# 前台与会话服务的共用样本

[协议参考](../../docs/protocol/README.md) · [SDK 入口](../README.md) · [会话服务](../../services/vfs/README.md)

不同宿主使用同一组样本检查 `vfs.v1` 的媒体封包和控制事件。模型服务的内部请求由会话服务的适配器负责转换。更换模型时，不应让前台直接依赖某个模型的帧格式。

| 样本 | 检查内容 |
| --- | --- |
| [uplink.bin](uplink.bin) | 上行 320 个采样，含头 656 字节 |
| [downlink.bin](downlink.bin) | 下行 480 个采样，含头 976 字节 |
| [tail.bin](tail.bin) | 下行尾帧 64 个采样，含头 144 字节，按有效长度计时 |
| [controls.json](controls.json) · [control.schema.json](control.schema.json) | 对照控制事件、代次与回执，覆盖相应测试子集 |

二进制样本由 [generate.py](generate.py) 生成，脚本会写入所在目录。检查时可将脚本单独放在临时目录执行并比较三份结果，不要手改生成的二进制文件。控制事件样本独立维护。

[会话契约测试](../../services/vfs/tests/test_contract.py)使用这些文件。通过样本测试不能证明设备采播、认证或模型推理已可用。

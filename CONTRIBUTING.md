# 参与开发

先看[需求](specs/001-voice-call/spec.md)、[计划](specs/001-voice-call/plan.md)和[任务](specs/001-voice-call/tasks.md)。用能复现问题的最小输入写回归用例，再修改所属模块。跨模块变更按[接口清单](docs/develop/README.md)对齐两端。

## 本地检查

从项目根目录按改动范围运行。Go 模块要求 Go 1.22+，竞态检测还需要受支持的平台和 C 工具链。Web 检查使用带内置测试运行器的 Node.js。Python 检查在服务目录运行。

```sh
services/vfs/build.sh test -race
(cd services/memory && go test -race ./...)
(cd services/vfs/app/memory_adapter && go test -race ./...)
(cd sdks/go && go test -race ./...)
node --test web/app/test-board.mjs web/app/test-caption.mjs
(cd services/vfs && python3 -B -m unittest discover -s tests)
git diff --check
```

协议修改还需核对[共用样本](sdks/protocol/README.md)。涉及宿主、模型和工具的改动，按[对应部署手册](docs/deploy/README.md)从用户入口复验。只用合成或已获准的输入，压测在独立实例运行。

## 提交前

- 聚焦一项行为，给出复现条件、预期与实际结果、验证命令和未测项。对比延迟时写明计时起止点、样本数和失败数。
- 同步修改现有文档和示例，检查相对链接。协议样本等生成物从源文件再生成。
- 检查差异和新增文件。只提供无凭据模板，不提交本机配置、声纹、原始通话、日志、缓存或安装包。
- 新依赖需注明来源、用途及许可条件。第三方材料保留原声明。

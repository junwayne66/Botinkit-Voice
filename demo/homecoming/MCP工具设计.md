# Mac 生活助理 · 工具边界

[演示脚本](./演示脚本.md) · [实际适配器](../../sdks/go/deploy/macos/tools.cjs) · [依赖锁](../../sdks/go/deploy/macos/mcp/package-lock.json)

| 能力 | 执行者 | 证据 |
|---|---|---|
| 查看目录、读文本 | Filesystem MCP。只读随包目录 | `list_directory`、`read_text_file` 的返回值 |
| 打开网页、取内容 | Playwright MCP。用独立 Chrome 上下文读已列书签 | `browser_navigate`、页面成功响应和 `browser_snapshot` |
| 搜索公开内容 | Mac 宿主把 `browser_search` 映射到 Playwright MCP 的 `browser_navigate` 和 `browser_snapshot`，只在当前话语明确要求搜索时调用 | 搜索引擎、查询词和页面相符，且有可见结果标题。Google 需要验证时不换引擎，不宣称已查到 |
| 提议计时、保存笔记、查询状态 | VFS 内置[任务队列](../../services/vfs/app/harness/tasks/queue.go) | 确认受理、任务状态和已验摘要的文件正文 |
| 算份量、对比两条价格、解释原因 | 同一对话模型利用已有材料 | 对照来源，只在实际读资料时算工具调用 |

常规入口和合成复验共用同一个已安装的宿主。

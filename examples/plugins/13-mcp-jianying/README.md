# 13 · 剪映专业版 MCP

剪映官方自己提供了 MCP：`@capcut/jianying-mcp`（npm，stdio）。它不是"改草稿文件"的逆向桥——
宿主用 `npx` 拉起官方连接器，连接器再和**本机剪映客户端**以及剪映云端 Agent 协同，
剪辑、字幕、口播去水词、智能包装、预览、导出都走官方通道。配套的 `jianying-create`
技能（`skills/jianying-create/`）来自剪映官方分发的 Skill 压缩包，原样随插件一起装。

> **为什么不在内置目录里？**
> 它要求剪映专业版装在**和 go-magic 同一台机器**上，且版本 ≥ 11.9.1。go-magic 常部署在服务器上，
> 内置成目录条目就是"点了必然失败"的一条——`06–13` 都是这个原因。

## 前置条件

1. 本机装 **Node.js ≥ 18.17**（提供 `npx`；官方包 `engines.node` 要求）；
2. 本机装 **剪映专业版**（支持 Windows x64 / macOS Intel & Apple Silicon；**不支持 Linux**），
   且版本 **≥ 11.9.1**。旧版会在第一个业务调用时返回 `client_upgrade_required`，
   回执里会给出官方自动升级引导（`install_jianying` 工具可走内置升级通道）；
3. 剪映已登录（登录在剪映客户端里完成，插件不代填账号）；
4. 装本插件并连接：

```bash
magic plugin install ./examples/plugins/13-mcp-jianying
```

## 这个插件装了什么

| 组件 | 位置 | 作用 |
|---|---|---|
| MCP server `jianying` | `mcp.json` | `npx -y --registry=https://registry.npmjs.org/ @capcut/jianying-mcp@latest`，stdio，自动跟随 latest |
| Skill `jianying-create` | `skills/jianying-create/` | 官方创作技能：场景路由（`hub` 画布 / `editor` 多轨时间线）、回执驱动状态机、交互卡片、安全红线，附 6 篇 `references/` |

工具数量随官方版本变化（实测 `0.8.123` 为 30 个），按用途分几类：

- **草稿/工程**：`list_projects`、`create_project`、`open_project`、`get_jianying_state`、`get_agent_sessions`、`switch_agent_session`、`find_nodes`
- **制作任务**：`create_and_submit_task`、`open_and_submit_task`、`resume_open_and_submit_task`、`submit_task`、`get_task`、`cancel_task`、`respond_interaction`
- **预览/导出**：`preview_video`、`export_video`、`preview_export_artifact`
- **安装/登录/卡片**：`get_jianying_installation`、`install_jianying`、`show_task_interaction`、`show_client_install`、`show_client_update`、`get_jianying_login_state`、`interaction_card_action`、`video_card_action`、`video_card_player`
- **杂项**：`set_assistant`、`set_editor_window_layout`、`get_deeplink`、`claim_invite_reward`

## 两点现实约束

- **会消耗剪映积分**：提交制作任务、生成素材走的是剪映的云端额度。官方技能要求在首次提交任务前把数据与积分告知原样输出给用户，
  不要替用户确认付费/登录/系统授权。
- **交互卡片（MCP Apps）**：`preview_video`、`show_task_interaction`、`preview_export_artifact` 等工具带
  `_meta.ui.resourceUri`，go-magic 已作为 MCP Apps 宿主支持：握手时声明
  `io.modelcontextprotocol/ui` 扩展，读取 `ui://` 资源并在沙箱 iframe 中渲染卡片，卡片里的按钮通过宿主桥接
  调用 `video_card_action` / `video_card_player` 等仅 app 可见的工具（这类工具不会暴露给模型）。
  连接器在握手时探测宿主能力，**升级 go-magic 后需要重启或重新连接一次剪映 MCP** 才会按新能力回卡片；
  草稿检索、建/开工程、提交任务、跟进状态、导出等主链路在无卡片环境仍以文本回执为准。

## 失败长什么样

| 现象 | 原因 |
|---|---|
| 进程立刻退出 / 握手超时 | `npx` 不在 PATH，或拉包失败（内网/代理）。先手动跑 `npx -y --registry=https://registry.npmjs.org/ @capcut/jianying-mcp@latest --version` 确认能出 `0.8.x` |
| 工具调用返回 `client_upgrade_required` | 本机剪映版本 `< 11.9.1`（实测 11.8.6 即命中）。按回执引导升级剪映客户端后再试 |
| 需要登录 / 出现登录指引 | 剪映客户端没登录，在客户端里登录后重试 |
| 连接成功但剪映没被唤起 | 首次调用业务工具时由连接器唤起客户端；`get_jianying_state`（`kind:"editor"`）会报告客户端与工程状态 |

## 实测记录（2026-12-29）

- `0.8.123`：`initialize` 成功（`serverInfo.name = jianying-hub-mcp`），`tools/list` 返回 30 个工具；
- 本机剪映为 `11.8.6.14891`，调用 `list_projects` 返回 `client_upgrade_required`
  （要求 `11.9.1+`，`mcpVersion: 0.8.123`）——版本门槛是真实存在的，先升剪映再验收业务链路。

## 参考

- 官方接入说明：<https://jianying.com/jianying-pc-mcp.md>
- npm 包：<https://www.npmjs.com/package/@capcut/jianying-mcp>

import { request } from './client'

/**
 * MCP Apps（SEP-1865）交互卡片后端桥接。
 *
 * 卡片 iframe 不能直接访问 MCP server：它通过 postMessage 把 ui/initialize、
 * tools/call、resources/read 等请求发给宿主（McpAppCard），宿主再转发到
 * 下面两个接口，由后端代理回 mcp.Manager。
 */

/** 工具调用附带的交互卡片描述（与后端 types.ToolUI 字段一一对应） */
export interface ToolUI {
  resource_uri: string
  /** mcp（独立连接器）| plugin（插件 MCP） */
  source?: string
  /** 后端 Manager 的 server key */
  server?: string
  /** MCP 原始工具名 */
  tool?: string
  /** tools/call 结果里的 structuredContent（卡片内容的主要数据源） */
  structured_content?: unknown
  /** tools/call 结果里的 _meta */
  meta?: unknown
}

export interface McpResourceContents {
  uri: string
  mimeType?: string
  text?: string
  blob?: string
  _meta?: Record<string, unknown>
}

export interface McpResourceReadResult {
  contents?: McpResourceContents[]
}

export interface McpAppToolCallResult {
  content?: unknown[]
  structuredContent?: unknown
  isError?: boolean
  _meta?: unknown
}

export interface McpAppTarget {
  source?: string
  server: string
}

/** 读取 MCP 资源（ui:// 卡片 HTML、卡片里的封面/视频分片等） */
export async function readMcpAppResource(
  target: McpAppTarget & { uri: string },
): Promise<McpResourceReadResult> {
  return request('/mcp/apps/read', {
    method: 'POST',
    body: JSON.stringify({
      source: target.source || 'mcp',
      server: target.server,
      uri: target.uri,
    }),
    timeoutMs: 60000,
  })
}

/** 卡片 iframe 发起的 tools/call 代理（可能有副作用，不自动重试） */
export async function callMcpAppTool(
  target: McpAppTarget & { name: string; arguments?: Record<string, unknown> },
): Promise<McpAppToolCallResult> {
  return request('/mcp/apps/call', {
    method: 'POST',
    body: JSON.stringify({
      source: target.source || 'mcp',
      server: target.server,
      name: target.name,
      arguments: target.arguments || {},
    }),
    timeoutMs: 180000,
    retries: 0,
  })
}

/** 卡片发来的用户消息（ui/message）通过这个 DOM 事件交给 ChatView 填入输入框 */
export const MCP_APP_MESSAGE_EVENT = 'magic:mcp-app-message'

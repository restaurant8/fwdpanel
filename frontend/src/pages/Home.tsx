import { Card, Collapse, Typography } from 'antd'
import { createElement, type ReactNode } from 'react'
import { useAuth } from '../App'

const pre = { margin: 0, padding: 12, background: 'rgba(150,150,150,0.1)', borderRadius: 6, fontSize: 13 }

const formatting = new Set(['p', 'br', 'b', 'strong', 'em', 'i', 's', 'u', 'ol', 'ul', 'li', 'h2', 'h3', 'h4', 'blockquote', 'code', 'pre', 'hr', 'div', 'span', 'a'])

// template 内容不会加载远端资源。仅把白名单里的排版元素和安全链接重建为 React 节点。
function noticeMarkup(value: string): ReactNode {
  const template = document.createElement('template')
  template.innerHTML = value
  let count = 0
  function visit(root: Node, depth: number): ReactNode[] {
    const nodes: ReactNode[] = []
    for (const child of root.childNodes) {
      if (++count > 5000 || depth > 24) break
      if (child.nodeType === Node.TEXT_NODE) nodes.push(child.textContent)
      if (!(child instanceof Element) || !formatting.has(child.localName)) continue
      const tag = child.localName
      const content = visit(child, depth + 1)
      if (tag === 'a') {
        try {
          const url = new URL(child.getAttribute('href') || '', window.location.origin)
          if (['https:', 'http:'].includes(url.protocol) && !url.username && !url.password) {
            nodes.push(<a key={count} href={url.href} target="_blank" rel="noopener noreferrer">{content}</a>)
            continue
          }
        } catch { /* 无效地址只显示文字 */ }
        nodes.push(...content)
      } else {
        nodes.push(createElement(tag, { key: count }, tag === 'br' || tag === 'hr' ? undefined : content))
      }
    }
    return nodes
  }
  return visit(template.content, 0)
}

export default function Home() {
  const { site, user } = useAuth()
  const notice = site.notice.trim()
  return (
    <Card>
      <Typography.Paragraph style={{ marginBottom: 28 }}>
        <Typography.Title level={4}>欢迎使用</Typography.Title>
        <Typography.Title level={4}>面板版本: {site.version}</Typography.Title>
        {user.admin && <>
          <Typography.Title level={4}>节点端版本: {site.node_version}</Typography.Title>
          <a href="https://nyanpass.pages.dev/" rel="noreferrer" target="_blank">NyanPass 参考文档</a>
        </>}
      </Typography.Paragraph>
      <Card title="站点公告" style={{ marginBottom: 14 }}>
        {notice.startsWith('<') ? (
          <div>{noticeMarkup(notice)}</div>
        ) : (
          <div style={{ whiteSpace: 'pre-wrap', fontSize: 18 }}>{notice}</div>
        )}
      </Card>
      <Collapse
        items={[
          {
            key: 'site',
            label: '站点信息',
            children: <pre style={pre}>{JSON.stringify({ ...site, notice: undefined }, null, 2)}</pre>,
          },
          {
            key: 'be',
            label: '后端信息',
            children: <pre style={pre}>{JSON.stringify({ version: site.version, is_admin: user.admin }, null, 2)}</pre>,
          },
        ]}
      />
    </Card>
  )
}

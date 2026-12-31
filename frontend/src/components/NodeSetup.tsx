import { useEffect, useRef, useState } from 'react'
import { Alert, App, Button, Col, Dropdown, Form, Input, Modal, Row, Select, Space, Spin, Switch, Typography } from 'antd'
import { BugOutlined, CloudDownloadOutlined, CopyOutlined, SettingOutlined } from '@ant-design/icons'
import type { AdminGroup } from '../api'
import { useAuth } from '../App'
import { copyText, errMsg, groupJSON, nodeYAML, remoteHTTPPanel } from '../util'
import { fetchManifest, installDefaults, nodeArchs, nodePermissions, nodeInstallCommand, nodeQuickCommand, validateProxyLink, type InstallOptions, type Manifest } from '../nodeInstall'
import { nodeProxyStore, withoutInstallProxy } from '../nodeProxyPrefs'

function ConfigBlock({ title, text }: { title: string; text: string }) {
  const [show, setShow] = useState(false)
  return (
    <>
      <Typography.Paragraph strong copyable={{ text }} style={{ marginBottom: 4 }}>{title}</Typography.Paragraph>
      <Button size="small" onClick={() => setShow(!show)}>{show ? '隐藏内容' : '显示敏感内容'}</Button>
      <Typography.Paragraph>
        <pre style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere', maxHeight: 260, overflowY: 'auto' }}>{show ? text : '内容已隐藏，复制时包含完整凭据'}</pre>
      </Typography.Paragraph>
    </>
  )
}

type Props = { group: AdminGroup; personal?: boolean }
type Mode = 'online' | 'offline' | 'config'

function includesCredentials(opts: InstallOptions) {
  return !!((opts.installProxy && opts.installProxyURL?.trim()) || (opts.communication === 'preset' && opts.communicationURL?.trim()))
}

function useCopyCommand(origin: string) {
  const { message, modal } = App.useApp()
  return async (text: string, opts: InstallOptions) => {
    const sensitive = includesCredentials(opts)
    try {
      await copyText(text)
      if (!opts.update && remoteHTTPPanel(origin)) message.warning('已复制旧版 HTTP 命令。对接密钥将明文传输，建议先为面板启用 HTTPS。')
      else message.success(opts.update ? '已复制升级命令，请在节点服务器以 root 在 Bash 中运行。' :
        '已复制，请在节点服务器以 root 在 Bash 中运行。命令含组密钥，请勿分享，并清理剪贴板和终端历史。')
      if (sensitive) message.warning('命令包含可还原的代理凭据，请注意剪贴板和终端历史。')
    } catch {
      const show = () => { modal.info({ width: 650, title: '手动复制', content: <ConfigBlock title="安装命令" text={text} /> }) }
      if (!sensitive) { show(); return }
      modal.confirm({
        title: '剪贴板不可用，是否显示命令？', content: '命令包含可还原的代理凭据。请确认无人旁观或录屏。',
        okText: '显示命令', cancelText: '取消', onOk: show,
      })
    }
  }
}

function InstallPanel({ group, personal, offline, store }: Props & { offline: boolean; store: ReturnType<typeof nodeProxyStore> }) {
  const { site } = useAuth()
  const origin = site.node_base_url || window.location.origin
  const { message } = App.useApp()
  const copy = useCopyCommand(origin)
  const [memory, setMemory] = useState(store.read)
  const [opts, setOpts] = useState<InstallOptions>(() => ({
    ...installDefaults(site), arch: offline ? nodeArchs[0] : undefined,
    ...(offline && memory.saved ? withoutInstallProxy(memory.saved) : memory.saved),
  }))
  const change = (patch: Partial<InstallOptions>) => setOpts(prev => ({ ...prev, ...patch }))
  const [sums, setSums] = useState<Manifest>()
  const [failure, setFailure] = useState('')
  const [attempt, setAttempt] = useState(0)
  useEffect(() => {
    const controller = new AbortController()
    setFailure('')
    fetchManifest(controller.signal).then(setSums).catch(e => { if (!controller.signal.aborted) setFailure(errMsg(e)) })
    return () => controller.abort()
  }, [attempt])
  let text = ''
  let quick = ''
  let error = failure
  if (sums) {
    try {
      const legacy = remoteHTTPPanel(origin)
      text = nodeInstallCommand(group, origin, legacy, !!personal, sums, opts)
      quick = nodeQuickCommand(group, origin, legacy, sums, opts)
    } catch (e) { error = errMsg(e) }
  }
  const archive = 'nodeclient_' + opts.arch + '.tar.gz'
  const remember = () => {
    try {
      setMemory({ saved: store.save(opts, offline) })
      message.success('本机已记住此设备组的代理，快捷复制时会自动带入。')
    } catch (e) { message.error(errMsg(e)) }
  }
  const forget = () => {
    try {
      store.remove()
      setMemory({})
      change({ installProxy: false, installProxyURL: undefined, communication: 'preserve', communicationURL: undefined })
      message.success('已删除本机记住的代理，节点现有配置保持不变。')
    } catch (e) { message.error(errMsg(e)) }
  }
  const canRemember = opts.communication !== 'clear' && (opts.installProxy || opts.communication !== 'preserve' || (offline && memory.saved?.installProxy))
  const mirrors = <Row gutter={16}>
    <Col xs={24} sm={12}><Form.Item label="海外主线路">
      <Input value={opts.overseas} placeholder="https://overseas.example.com" onChange={e => change({ overseas: e.target.value })} />
    </Form.Item></Col>
    <Col xs={24} sm={12}><Form.Item label="备用镜像" tooltip="最多 6 个 HTTPS 站点，每行一个。需同步面板的 /download/ 目录。">
      <Input.TextArea autoSize={{ minRows: 1, maxRows: 4 }} value={opts.mirrors} placeholder="留空使用面板及已填线路" onChange={e => change({ mirrors: e.target.value })} />
    </Form.Item></Col>
  </Row>
  return (
    <Form layout="vertical" className="node-setup" component="div">
      <Typography.Paragraph type="secondary" style={{ overflowWrap: 'anywhere' }}>
        {opts.update ? '保留已安装节点的面板地址' : <>节点通信地址　<Typography.Text code>{origin}</Typography.Text></>}
      </Typography.Paragraph>
      <Row gutter={16}>
        <Col xs={24} sm={12}>
          <Form.Item label="操作">
            <Select value={opts.update ? 'update' : 'install'} onChange={v => change({ update: v === 'update' })}
              options={[{ value: 'install', label: '安装节点' }, { value: 'update', label: '升级已有服务' }]} />
          </Form.Item>
        </Col>
        <Col xs={24} sm={12}>
          {opts.update ? <Form.Item label="原服务名">
            <Input value={opts.service} onChange={e => change({ service: e.target.value })} />
          </Form.Item> : <Form.Item label="失联恢复有效期" tooltip="从上次写入有效配置时算起。仅 HTTPS 面板或直连本机 HTTP 支持。">
            <Select value={opts.ttl} onChange={ttl => change({ ttl })} options={['0', '1h', '6h', '24h', '72h', '168h']
              .map(value => ({ value, label: value === '0' ? '关闭恢复' : value === '24h' ? '节点默认（24 小时）' : value.slice(0, -1) + ' 小时' }))} />
          </Form.Item>}
        </Col>
      </Row>
      {!opts.update && <Form.Item label="面板管理员权限" extra="仅支持可信 HTTPS 或直连本机面板。远程卸载还需要安装器托管的服务。">
        <Row gutter={[12, 8]}>
          {nodePermissions.map(([key, label]) => (
            <Col span={12} key={key}>
              <Space size={8}>
                <Switch aria-label={'允许面板' + label} checked={opts[key]} onChange={allow => change({ [key]: allow })} />
                {label}
              </Space>
            </Col>
          ))}
        </Row>
        {(opts.allowTerminal || opts.allowUninstall) && <Alert style={{ marginTop: 10 }} type="warning" showIcon
          message={(opts.allowTerminal ? '在线终端可用节点权限执行命令，通常为 root。' : '') +
            (opts.allowUninstall ? '远程卸载可删除节点程序和配置。' : '') + '请确认信任面板管理员。'} />}
      </Form.Item>}
      {offline ? <>
        <Form.Item label="Linux 节点架构" extra="先把所选安装包上传到服务器，在安装包所在目录执行命令。">
          <Select value={opts.arch} onChange={arch => change({ arch })} options={nodeArchs.map(a => ({ label: a.replace('linux_', ''), value: a }))} />
        </Form.Item>
        {sums?.[archive] && <div style={{ marginBottom: 20 }}>
          <Typography.Link download href={'/download/' + archive}><CloudDownloadOutlined /> 下载 {archive}</Typography.Link>
          <Typography.Paragraph type="secondary" copyable={{ text: sums[archive] }} style={{ fontSize: 12, wordBreak: 'break-all', margin: '6px 0 0' }}>
            SHA256 {sums[archive]}
          </Typography.Paragraph>
        </div>}
      </> : <>
        <Form.Item label="下载线路" extra={opts.route === 'auto' ? '比较可用下载源的响应时间，下载或校验失败时切换下一条线路。' : undefined}>
          <Select value={opts.route} onChange={route => change({ route })} options={[
            { value: 'auto', label: '自动探测线路' }, { value: 'overseas', label: '海外主线路优先' }, { value: 'panel', label: '仅当前面板' },
          ]} />
        </Form.Item>
        {opts.route === 'auto' && <details open={error.includes('镜像') || error.includes('线路') || undefined}>
          <summary>海外主线路与备用镜像{opts.mirrors || opts.overseas ? '（已配置）' : '（可选）'}</summary>
          {mirrors}
        </details>}
        {opts.route === 'overseas' && mirrors}
        <Row gutter={16}>
          {!opts.update && <Col xs={24} sm={12}><Form.Item label="安装前检查面板" extra="新装前检查通信线路，失败时停止安装。">
            <Switch aria-label="安装前检查面板" checked={opts.checkPanel} onChange={checkPanel => change({ checkPanel })} />
          </Form.Item></Col>}
          <Col xs={24} sm={opts.update ? 24 : 12}><Form.Item label="安装代理" extra="用 HTTP、HTTPS、SOCKS5 或 SOCKS5H 下载脚本和程序。">
            <Switch aria-label="安装代理" checked={opts.installProxy} onChange={v => change(v ? { installProxy: true } : { ...withoutInstallProxy(opts), installProxyURL: undefined })} />
          </Form.Item></Col>
        </Row>
        {opts.installProxy && <Form.Item label="安装代理链接" extra="可预填完整链接，留空则在节点终端隐藏输入。">
          <Input.Password aria-label="安装代理链接" autoComplete="new-password" visibilityToggle={false} allowClear
            placeholder="例如 socks5://user:pass@host:1080" value={opts.installProxyURL ?? ''} onChange={e => change({ installProxyURL: e.target.value })} />
        </Form.Item>}
      </>}
      <Form.Item label="通信代理" extra="仅用于节点同步、控制和面板下发的升级，业务转发不经过此代理。支持 HTTP、HTTPS、SOCKS5、SOCKS5H、SS、Trojan 和 TUIC v5。">
        <Select aria-label="通信代理" value={opts.communication} onChange={communication => change({ communication, communicationURL: undefined })} options={[
          { value: 'preserve', label: '保留现有设置' }, { value: 'prompt', label: '在节点终端输入并保存链接' },
          { value: 'preset', label: '预填通信代理链接' },
          ...(opts.installProxy ? [{ value: 'reuse', label: '保存并复用安装代理' }] : []),
          { value: 'clear', label: '清除 NYA_PROXY 设置' },
        ]} />
      </Form.Item>
      {opts.communication === 'preset' && <Form.Item label="通信代理链接" required>
        <Input.Password aria-label="通信代理链接" autoComplete="new-password" visibilityToggle={false} allowClear
          placeholder="粘贴完整代理链接" value={opts.communicationURL ?? ''} onChange={e => change({ communicationURL: e.target.value })} />
      </Form.Item>}
      <Space direction="vertical" style={{ width: '100%' }}>
        {opts.communication === 'prompt' && <Typography.Text type="secondary">运行命令时在节点终端隐藏输入通信代理链接。</Typography.Text>}
        {opts.communication === 'clear' && <Alert type="warning" showIcon message="执行此命令会清除节点通信代理。此操作仅限本次命令。" />}
        {opts.update && <Alert type="info" showIcon message="升级保留原服务的面板、组密钥、启动参数和原有远程授权。通信代理按上方选项处理。" />}
        <Typography.Text type="secondary">
          在节点服务器输入 <Typography.Text code>fwd</Typography.Text>，选择对应服务后可用「6 通信代理」修改代理，或用「8 配置与高级操作」更改授权。保存并重启会中断该节点现有连接。
        </Typography.Text>
        {memory.error && <Alert type="error" showIcon message={memory.error} action={<Button size="small" onClick={() => setMemory({})}>仅用本次设置</Button>} />}
        {includesCredentials(opts) && <Alert type="warning" showIcon message="命令包含可还原的代理凭据。请保护剪贴板和终端历史，勿分享命令。" />}
        {(canRemember || memory.saved || memory.error) && <>
          <Typography.Paragraph type="secondary" style={{ marginBottom: 8 }}>
            代理链接不会提交给面板，执行命令后才会影响节点。记住的链接会明文保存在此浏览器，请勿在共享设备上保存。
            {offline && '离线保存仅更新通信代理，删除会移除该组的两项本机设置。'}
          </Typography.Paragraph>
          <Space wrap>
            {canRemember && <Button onClick={remember}>{memory.saved ? '更新已记住的代理' : '记住此设备组的代理'}</Button>}
            {(memory.saved || memory.error) && <Button danger type="link" onClick={forget}>删除已记住的代理</Button>}
          </Space>
          {memory.saved && <Typography.Paragraph type="secondary" style={{ margin: '8px 0 0' }}>快捷复制沿用已记住的设置，本次修改需单独保存。</Typography.Paragraph>}
        </>}
        {error && <Alert type="error" message={error} action={failure ? <Button size="small" onClick={() => setAttempt(n => n + 1)}>重试</Button> : undefined} />}
      </Space>
      <Space wrap style={{ marginTop: 16 }}>
        {quick && <Button type="primary" disabled={!!memory.error} onClick={() => copy(quick, opts)} icon={<CopyOutlined />}>复制一行安装命令</Button>}
        <Button type={quick ? 'default' : 'primary'} disabled={!text || !!memory.error} onClick={() => copy(text, opts)} icon={<CopyOutlined />}>
          {quick ? '复制完整命令' : '复制' + (offline ? '离线' : '在线') + (opts.update ? '升级' : '安装') + '命令'}
        </Button>
        {quick && <Typography.Text type="secondary">请在 Bash 中运行。缺少 curl、sha256sum 或系统证书时，请用完整命令自动补装。</Typography.Text>}
        {!sums && !error ? <Spin size="small" /> : <Typography.Text type="secondary">{opts.update ? '请以 root 在 Bash 中运行' : '命令包含组密钥，请妥善保管'}</Typography.Text>}
      </Space>
    </Form>
  )
}

export function NodeSetup({ group, personal = false }: Props) {
  const { message } = App.useApp()
  const { site, user } = useAuth()
  const origin = site.node_base_url || window.location.origin
  const store = nodeProxyStore(window.location.origin, user, group, validateProxyLink)
  const copy = useCopyCommand(origin)
  const [view, setView] = useState<Mode>()
  const [remembered, setRemembered] = useState(false)
  const pending = useRef<AbortController>()
  useEffect(() => () => pending.current?.abort(), [store.key, group.token, origin, personal])
  const label = group.name + ' (#' + group.id + ')'
  const copyCommand = async () => {
    pending.current?.abort()
    const controller = new AbortController()
    pending.current = controller
    try {
      const sums = await fetchManifest(controller.signal)
      if (controller.signal.aborted) return
      const memory = store.read()
      if (memory.error) { setView('online'); return }
      const opts = { ...installDefaults(site), ...memory.saved, route: 'panel' as const }
      const legacy = remoteHTTPPanel(origin)
      const quick = nodeQuickCommand(group, origin, legacy, sums, opts)
      await copy(quick || nodeInstallCommand(group, origin, legacy, personal, sums, opts), opts)
    } catch (e) {
      if (!controller.signal.aborted) message.error(errMsg(e))
    }
  }
  const titles = { online: '在线部署', offline: '离线部署', config: '节点配置' }
  const items = [
    { key: 'group', label: label + (remembered ? ' · 已记住代理' : ''), disabled: true },
    { key: 'permissions', label: '新装默认允许重启、升级、终端和卸载', disabled: true },
    { key: 'command', icon: <CopyOutlined />, label: remembered ? '复制安装命令（含已记住的代理）' : '复制一行安装命令', onClick: copyCommand },
    { key: 'online', icon: <SettingOutlined />, label: '在线部署与代理设置', onClick: () => setView('online') },
    { key: 'offline', icon: <CloudDownloadOutlined />, label: '离线部署', onClick: () => setView('offline') },
    { key: 'config', icon: <BugOutlined />, label: '查看节点配置（调试用）', onClick: () => setView('config') },
  ]
  return (
    <>
      <Dropdown menu={{ items }} trigger={['click']} onOpenChange={open => { if (open) setRemembered(!!store.read().saved) }}>
        <Button size={personal ? 'small' : 'middle'} type={personal ? 'primary' : 'default'}>对 接</Button>
      </Dropdown>
      {view && (
        <Modal title={titles[view] + ' · ' + label} open onCancel={() => setView(undefined)} footer={null} width={620} style={{ top: 24 }}>
          {remoteHTTPPanel(origin) && <Alert showIcon type="warning" message="远程 HTTP 会明文发送密钥，不支持远程管理和可信的失联恢复。请先为面板启用 HTTPS。" />}
          {view === 'config' ? <>
            <p>将 config.yml 保存在节点工作目录，直接运行 ./nodeclient。请妥善保管组密钥。此配置允许面板管理员重启、升级、使用在线终端和远程卸载。终端可执行系统命令，卸载可删除节点配置且仅限安装器托管的服务。按需把相应的 enable 选项设为 false 即可关闭。</p>
            <ConfigBlock title="config.yml" text={nodeYAML(group, origin)} />
            <ConfigBlock title="已保存的设备组高级配置（面板自动下发）" text={groupJSON(group.config)} />
          </> : <InstallPanel key={store.key + view} store={store} group={group} personal={personal} offline={view === 'offline'} />}
        </Modal>
      )}
    </>
  )
}

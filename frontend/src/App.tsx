import { createContext, lazy, Suspense, useCallback, useContext, useEffect, useMemo, useState } from 'react'
import { Link, Navigate, Route, Routes, useLocation, useNavigate } from 'react-router-dom'
import { App as AntApp, ConfigProvider, Drawer, Dropdown, Layout, Menu, Spin, theme } from 'antd'
import zhCN from 'antd/locale/zh_CN'
import {
  ApiOutlined, AreaChartOutlined, BranchesOutlined, DashboardOutlined, ClusterOutlined, ToolOutlined, HomeOutlined, LogoutOutlined, MenuOutlined, MoonFilled,
  SettingOutlined, ShoppingOutlined, SunFilled, TagOutlined, HistoryOutlined, BgColorsOutlined, ControlOutlined,
  UnorderedListOutlined, UserOutlined, DesktopOutlined, AimOutlined, NotificationOutlined, CloudServerOutlined, LineChartOutlined,
} from '@ant-design/icons'
import { api, getToken, sharedLogin, TOKEN_KEY, setToken, Site, User } from './api'
import Login from './pages/Login'
import Home from './pages/Home'
import UserInfo from './pages/UserInfo'
import Rules from './pages/Rules'
import Shop from './pages/Shop'
import Orders from './pages/Orders'
import Status from './pages/Status'
import LegacyStatus from './pages/LegacyStatus'
import LookingGlass from './pages/LookingGlass'
import MyEgress from './pages/MyEgress'
import AdminMain from './pages/admin/Main'
import AdminSettings from './pages/admin/Settings'
import AdminPush from './pages/admin/Push'
import AdminUsers from './pages/admin/Users'
import AdminUserGroups from './pages/admin/UserGroups'
import AdminOrders from './pages/admin/Orders'
import AdminPlans from './pages/admin/Plans'
import AdminRedeem from './pages/admin/Redeem'
import AdminDeviceGroups from './pages/admin/DeviceGroups'
import RouteHealth from './pages/admin/RouteHealth'
import Scheduling from './pages/admin/Scheduling'
import Operations from './pages/admin/Operations'
import History from './pages/admin/History'

const Services = lazy(() => import('./pages/admin/Services'))
const Rollouts = lazy(() => import('./pages/admin/Rollouts'))

interface Ctx {
  user: User
  site: Site
  reload: () => Promise<void>
}
const AppCtx = createContext<Ctx>(null!)
export const useAuth = () => useContext(AppCtx)

const defaultSite: Site = { title: '转发面板', allow_register: false, notice: '', version: '', node_version: '', allow_user_egress: false, tg_enabled: false, register_policy: 1 }

function pref(key: string) {
  try { return sessionStorage.getItem(key) } catch { return null }
}
function savePref(key: string, value: string) {
  try { sessionStorage.setItem(key, value) } catch { /* 存储被禁用时继续使用当前主题 */ }
}

export default function App() {
  const [user, setUser] = useState<User | null>(null)
  const [site, setSite] = useState<Site>(defaultSite)
  const [loading, setLoading] = useState(!!getToken())
  const [dark, setDark] = useState(() => pref('panel_dark') == null ? window.matchMedia('(prefers-color-scheme: dark)').matches : pref('panel_dark') === '1')
  const loc = useLocation()

  const reload = useCallback(async () => {
    api<Site>('GET', '/site').then(setSite).catch(() => {})
    if (!getToken()) return setUser(null)
    try {
      setUser(await api<User>('GET', '/user/me'))
    } catch {
      setUser(null)
    }
  }, [])

  useEffect(() => {
    const changed = (e: StorageEvent) => {
      if (e.key === TOKEN_KEY || e.key === null) window.location.reload()
    }
    window.addEventListener('storage', changed)
    return () => window.removeEventListener('storage', changed)
  }, [])
  useEffect(() => {
    reload().finally(() => setLoading(false))
  }, [reload])
  useEffect(() => {
    document.title = site.title
  }, [site.title])
  useEffect(() => {
    document.body.classList.toggle('dark', dark)
    savePref('panel_dark', dark ? '1' : '0')
  }, [dark])

  const [choice, setChoice] = useState(pref('panel_theme'))
  const policy = site.theme_policy ?? 0
  const glass = policy === 1 || (policy >= 2 && (choice ? choice === 'glass' : policy === 3))
  const changeTheme = () => {
    const value = glass ? 'classic' : 'glass'
    setChoice(value)
    savePref('panel_theme', value)
  }
  useEffect(() => {
    const bg = (input?: string) => {
      if (!input) return 'none'
      try {
        const u = new URL(input, location.href)
        if (['http:', 'https:'].includes(u.protocol)) return `url(${JSON.stringify(u.href)})`
      } catch { /* 无效背景地址使用默认底色 */ }
      return 'none'
    }
    document.body.classList.toggle('glass', glass)
    document.body.style.setProperty('--landscape', bg(site.bg_landscape || site.bg_portrait))
    document.body.style.setProperty('--portrait', bg(site.bg_portrait || site.bg_landscape))
  }, [glass, site.bg_landscape, site.bg_portrait])

  const bar = { dark, glass, changeTheme, setDark, site }
  const themeCfg = useMemo(() => ({ algorithm: dark ? theme.darkAlgorithm : theme.defaultAlgorithm }), [dark])

  let body
  if (loading) body = <Spin fullscreen />
  else if (!user)
    body = (
      <Layout style={{ minHeight: '100dvh', background: 'transparent' }}>
        <PanelBar {...bar} />
        <Layout.Content style={{ padding: 14 }}>
          <Routes>
            {['/login', '/register', '/register/:inviter'].map((path) => <Route key={path} path={path} element={<Login site={site} onLogin={reload} />} />)}
            <Route path="*" element={<Navigate to="/login" replace />} />
          </Routes>
        </Layout.Content>
      </Layout>
    )
  else if (['/status', '/tz', '/tz2'].includes(loc.pathname))
    body = (
      <AppCtx.Provider value={{ user, site, reload }}>
        {loc.pathname === '/tz' ? <LegacyStatus /> : <Status />}
      </AppCtx.Provider>
    )
  else
    body = (
      <AppCtx.Provider value={{ user, site, reload }}>
        <Shell {...bar} onLogout={() => setUser(null)} />
      </AppCtx.Provider>
    )

  return (
    <ConfigProvider locale={zhCN} theme={themeCfg}>
      <AntApp>{body}</AntApp>
    </ConfigProvider>
  )
}

type BarProps = { site: Site; glass: boolean; changeTheme: () => void; dark: boolean; setDark: (d: boolean) => void }

function PanelBar({ site, user, dark, glass, setDark, changeTheme, openMenu, logout }: BarProps & { user?: User; openMenu?: () => void; logout?: () => void }) {
  const { token } = theme.useToken()
  const nav = useNavigate()
  return (
    <Layout.Header className="panel-bar" style={{ background: dark ? 'rgba(0,0,0,.9)' : 'rgba(0,0,0,.3)', color: token.colorText }}>
      {openMenu && <MenuOutlined aria-label="菜单" onClick={openMenu} />}
      <h2>{site.title}</h2>
      <Dropdown.Button style={{ width: 'auto' }} icon={<UserOutlined />} placement="bottom"
        menu={{ items: [{ key: 'account', icon: user ? <LogoutOutlined /> : <UserOutlined />, label: user ? '退出' : '登录', onClick: () => user ? logout?.() : nav('/login') }] }}
        onClick={() => nav(user ? '/userinfo' : '/login')}>
        {user?.username ?? '未登录'}
      </Dropdown.Button>
      <button className="mode-button" aria-label={dark ? '切换浅色' : '切换深色'} onClick={() => setDark(!dark)}>
        {dark ? <SunFilled /> : <MoonFilled />}
      </button>
      {(site.theme_policy ?? 0) >= 2 && <button className="mode-button" aria-label={glass ? '切换到经典主题' : '切换到透明主题'} onClick={changeTheme}><BgColorsOutlined /></button>}
    </Layout.Header>
  )
}

function Shell(props: BarProps & { onLogout: () => void }) {
  const { user, site } = useAuth()
  const { token } = theme.useToken()
  const loc = useLocation()
  const nav = useNavigate()
  // 窄屏（手机）不放侧栏，改成顶栏左边的菜单按钮 + 抽屉
  const [wide, setWide] = useState(window.innerWidth >= 800)
  useEffect(() => {
    const resize = () => setWide(window.innerWidth >= 800)
    window.addEventListener('resize', resize)
    return () => window.removeEventListener('resize', resize)
  }, [])
  const canManage = user.admin || user.allow_device || site.allow_user_egress || user.has_egress
  const [menuOpen, setMenuOpen] = useState(false)
  useEffect(() => setMenuOpen(false), [loc.pathname])

  const item = (key: string, icon: React.ReactNode, label: string) => ({ key, icon, label: <Link to={key}>{label}</Link> })
  const openProbeInNewTab = sharedLogin()
  const items: any[] = [
    item('/', <HomeOutlined />, '主页'),
    item('/userinfo', <UserOutlined />, '个人中心'),
    item('/forward_rules', <UnorderedListOutlined />, '转发规则'),
    ...(canManage ? [item('/device_group', <DesktopOutlined />, '单端隧道')] : []),
    item('/shop', <ShoppingOutlined />, '商城'),
    item('/orders', <HistoryOutlined />, '我的订单'),
    ...(site.allow_looking_glass ? [item('/looking_glass', <AimOutlined />, 'LookingGlass')] : []),
    ...['tz', 'tz2'].map((key, i) => {
      const title = `节点状态 (${i ? '新' : '旧'})`
      return openProbeInNewTab
        ? { key, icon: <ApiOutlined />, label: <a href={`./${key}.html`} target="_blank" rel="noopener noreferrer">{title}</a> }
        : item('/' + key, <ApiOutlined />, title)
    }),
  ]
  if (user.admin)
    items.push({
      key: 'admin',
      label: '管理',
      children: [
        item('/admin/main', <DashboardOutlined />, '仪表盘'),
        item('/admin/services', <ToolOutlined />, '节点管理'),
        item('/admin/rollouts', <ClusterOutlined />, '批量管理'),
        item('/admin/routes', <LineChartOutlined />, '线路健康'),
        item('/admin/scheduling', <BranchesOutlined />, '全局智能调度'),
        item('/admin/operations', <ControlOutlined />, '智能运维'),
        item('/admin/history', <AreaChartOutlined />, '历史监控'),
        item('/admin/settings', <SettingOutlined />, '站点设置'),
        item('/admin/push_settings', <NotificationOutlined />, '推送通知'),
        item('/admin/users', <UserOutlined />, '用户管理'),
        item('/admin/user_group', <UserOutlined />, '用户组管理'),
        item('/admin/orders', <UnorderedListOutlined />, '订单管理'),
        item('/admin/plans', <ShoppingOutlined />, '套餐管理'),
        item('/admin/redeem', <TagOutlined />, '兑换码管理'),
        item('/admin/device_group', <CloudServerOutlined />, '设备组管理'),
        item('/admin/afflog', <UnorderedListOutlined />, '邀请记录'),
      ],
    })

  const menu = (
    <Menu
      mode="inline"
      selectedKeys={[loc.pathname]}
      defaultOpenKeys={['admin']}
      items={items}
      onClick={() => setMenuOpen(false)}
      style={{ borderInlineEnd: 0, minHeight: wide ? 'calc(100vh - 92px)' : undefined }}
    />
  )

  const logout = async () => {
    await api('POST', '/auth/logout').catch(() => {})
    setToken(null)
    props.onLogout()
    nav('/login')
  }

  return (
    <Layout style={{ minHeight: '100vh', background: 'transparent' }}>
      <PanelBar {...props} user={user} openMenu={wide ? undefined : () => setMenuOpen(true)} logout={logout} />
      <Layout hasSider={wide} style={{ padding: 14, gap: 14, background: 'transparent', alignItems: 'stretch' }}>
        {wide ? (
          <Layout.Sider width={200} style={{ background: props.glass ? 'transparent' : token.colorBgContainer }} trigger={null}>
            {menu}
          </Layout.Sider>
        ) : (
          <Drawer placement="left" width={300} closable={false} open={menuOpen} onClose={() => setMenuOpen(false)} title="导航菜单">
            {menu}
          </Drawer>
        )}
        <Layout.Content style={{ minWidth: 0, width: '100%', display: 'flex', flexDirection: 'column', gap: 14 }}>
          <Routes>
            <Route path="/" element={<Home />} />
            <Route path="/userinfo" element={<UserInfo />} />
            <Route path="/forward_rules" element={<Rules />} />
            {canManage && <Route path="/device_group" element={<MyEgress />} />}
            {site.allow_looking_glass && <Route path="/looking_glass" element={<LookingGlass />} />}
            <Route path="/shop" element={<Shop />} />
            <Route path="/orders" element={<Orders />} />
            {user.admin && (
              <>
                <Route path="/admin/main" element={<AdminMain />} />
                <Route path="/admin/services" element={<Suspense fallback={<Spin />}><Services /></Suspense>} />
                <Route path="/admin/rollouts" element={<Suspense fallback={<Spin />}><Rollouts /></Suspense>} />
                <Route path="/admin/routes" element={<RouteHealth />} />
                <Route path="/admin/scheduling" element={<Scheduling />} />
                <Route path="/admin/operations" element={<Operations />} />
                <Route path="/admin/history" element={<History />} />
                <Route path="/admin/settings" element={<AdminSettings />} />
                <Route path="/admin/push_settings" element={<AdminPush />} />
                <Route path="/admin/users" element={<AdminUsers />} />
                <Route path="/admin/user_group" element={<AdminUserGroups />} />
                <Route path="/admin/orders" element={<AdminOrders kind="orders" />} />
                <Route path="/admin/plans" element={<AdminPlans />} />
                <Route path="/admin/redeem" element={<AdminRedeem />} />
                <Route path="/admin/device_group" element={<AdminDeviceGroups />} />
                <Route path="/admin/afflog" element={<AdminOrders kind="afflog" />} />
              </>
            )}
            <Route path="*" element={<Navigate to="/" replace />} />
          </Routes>
        </Layout.Content>
      </Layout>
    </Layout>
  )
}
